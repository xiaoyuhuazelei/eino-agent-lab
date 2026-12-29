package agent

import (
	"context"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"

	"einoagent/config"
)

// 单次巡检的 read_file 护栏: 模型容易在首轮并行读十几个大文件, 把上下文与 token 预算一次撑爆,
// 所以除了 prompt 约束外, 再用工具中间件做硬限制(次数 + 返回总字节)。
const (
	auditMaxReadFiles = 6
	auditMaxReadBytes = 96 * 1024
)

// AuditInstruction 是代码巡检 Agent 的系统提示:
// 只读、先读代码再下结论、每条问题必须有路径与行号证据、只输出一个 JSON 对象。
const AuditInstruction = `你是一个只读的代码巡检专家: 阅读项目源码, 找出潜在 bug、安全风险和规范问题, 产出可执行的整改建议。

工作原则:
1. 只依据你实际读到的代码下结论。先用 read_file / search_code 核实, 再写入结论; 不要凭文件名、常见写法或猜测编造问题。
2. 每条问题必须给出工作区内的相对路径和准确行号(read_file 输出左侧的数字就是行号; search_code 输出格式为 路径:行号: 内容)。
3. 只报告有明确证据、值得整改的问题; 宁缺毋滥, 最多 12 条, 按严重程度排序。
4. 你只有只读工具(list_files / read_file / search_code), 不能修改文件, 也不要尝试写文件。
5. 避免重复: 任务里已经列出的 gofmt 格式问题不需要再报; 可以补充预检没有覆盖的语义问题。
6. 程序限制单次巡检最多完整读取 6 个文件(约 96 KB), 超出会被拒绝; 被拒绝后不要再重试 read_file, 请基于已读内容直接输出最终 JSON 结论。

重点关注:
- 潜在 bug: 错误处理遗漏、资源泄漏、并发竞态、边界条件、重试风暴、状态不一致。
- 安全风险: 路径穿越、命令/注入、敏感信息泄漏或硬编码、不安全的 TLS/随机数、无超时的网络调用。
- 规范与可维护性: 重复代码、职责混乱、注释/文档缺失、测试缺口、命名不清。

严重级别:
- P0: 安全漏洞、数据损坏、必然触发的崩溃或越权。
- P1: 明确的 bug 或可靠性隐患, 在常见场景下会出问题。
- P2: 规范、可维护性、测试或文档类改进。

输出格式(必须严格遵守):
最终回答只输出一个 JSON 对象, 不要 markdown 代码围栏, 不要任何解释性文字:
{"summary":"一句话总体评价","findings":[{"severity":"P0|P1|P2","category":"bug|security|style|test","file":"相对路径","line":123,"title":"简短问题标题","evidence":"源码证据(不超过150字)","impact":"可能造成的影响","fix":"具体可执行的整改建议"}]}

没有值得报告的问题时, findings 返回 []。`

// readGuard 返回限制 read_file 用量的工具中间件(其余工具原样透传)。
// 同一轮里模型可能并行发出多个 read_file 调用, 所以计数与字节累计都要加锁;
// 超出后不执行读取, 直接返回说明文字让模型用已读内容收尾。
func readGuard() compose.ToolMiddleware {
	var (
		mu    sync.Mutex
		files int
		bytes int
	)
	return compose.ToolMiddleware{
		Invokable: func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
			return func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
				if in == nil || in.Name != "read_file" {
					return next(ctx, in)
				}
				mu.Lock()
				if files >= auditMaxReadFiles {
					mu.Unlock()
					return &compose.ToolOutput{Result: "已达到单次巡检阅读上限(最多完整读取 6 个文件)。请不要再调用 read_file, 基于已读内容直接输出最终 JSON 结论。"}, nil
				}
				files++
				mu.Unlock()

				out, err := next(ctx, in)
				if err != nil {
					return out, err
				}
				if out == nil {
					return out, nil
				}
				mu.Lock()
				if bytes+len(out.Result) > auditMaxReadBytes {
					mu.Unlock()
					return &compose.ToolOutput{Result: "该文件会超出单次巡检的阅读字节上限(约 96 KB), 已跳过。请改用 search_code 定位关键行, 或基于已读内容直接输出最终 JSON 结论。"}, nil
				}
				bytes += len(out.Result)
				mu.Unlock()
				return out, nil
			}
		},
	}
}

// NewAuditRunner 装配只读的代码巡检 Agent:
// 复用与主助手相同的模型、token 预算与重试策略, 但工具集只有 list_files / read_file / search_code,
// 没有写文件与审批中间件; 并用 readGuard 中间件限制单次巡检的阅读量。
func NewAuditRunner(ctx context.Context, cfg config.Config, budget *TokenBudget) (*adk.Runner, error) {
	raw, err := NewModel(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var m model.ToolCallingChatModel = raw
	if budget != nil {
		m = wrapModelWithBudget(m, budget)
	}
	fs := FileTools{Root: cfg.Root}
	a, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          "code-auditor",
		Description:   "只读代码巡检 Agent: 读取项目代码, 自动找潜在 bug、安全风险与规范问题",
		Instruction:   AuditInstruction,
		Model:         m,
		MaxIterations: 16,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{
					NewListFilesTool(fs),
					NewReadFileTool(fs),
					NewSearchCodeTool(fs),
				},
				// 阅读护栏在外层, 报错恢复在内层
				ToolCallMiddlewares: []compose.ToolMiddleware{
					readGuard(),
					RecoverToolError(), // 只读工具报错交还模型调整, 不中断整轮巡检
				},
			},
		},
		ModelRetryConfig: newModelRetryConfig(),
	})
	if err != nil {
		return nil, err
	}
	return adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           a,
		EnableStreaming: false,
		CheckPointStore: CheckPointStoreFor(cfg),
	}), nil
}
