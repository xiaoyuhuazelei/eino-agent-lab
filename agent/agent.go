// Package agent 用 Eino ADK 装配 ChatModelAgent、工具集与 Runner。
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"einoagent/config"
)

// headerTransport 为 OpenCode Go 等端点注入必需的请求头。
type headerTransport struct {
	base   http.RoundTripper
	header map[string]string
}

func (t headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range t.header {
		clone.Header.Set(k, v)
	}
	return t.base.RoundTrip(clone)
}

// NewModel 按配置构造支持 function calling 的 Eino ChatModel。
func NewModel(ctx context.Context, cfg config.Config) (*openai.ChatModel, error) {
	opts := &openai.ChatModelConfig{
		APIKey:  cfg.APIKey,
		BaseURL: cfg.BaseURL,
		Model:   cfg.Model,
		Timeout: 60 * time.Second,
		ExtraFields: map[string]any{
			"thinking": map[string]any{"type": "disabled"},
		},
	}
	if cfg.IsOpenCode() {
		opts.HTTPClient = &http.Client{
			Timeout: 60 * time.Second,
			Transport: headerTransport{
				base: http.DefaultTransport,
				header: map[string]string{
					"User-Agent":         "eino-agent-lab/1.0",
					"x-opencode-session": cfg.SessionID,
				},
			},
		}
	}
	return openai.NewChatModel(ctx, opts)
}

// NewRunner 装配一个带工具、重试与 system prompt 的 Eino Runner(非流式, 评测用)。
// checkpoint 默认落在 <Root>/traces/checkpoints, 供 HITL 审批中断/恢复使用。
func NewRunner(ctx context.Context, cfg config.Config) (*adk.Runner, error) {
	return NewRunnerWithStore(ctx, cfg, CheckPointStoreFor(cfg))
}

// NewStreamingRunner 与 NewRunner 相同, 但打开 RunnerConfig.EnableStreaming,
// 模型输出以流式事件到达, 配合 AskWithMessages 的 onMessage 增量打印(CLI 用)。
func NewStreamingRunner(ctx context.Context, cfg config.Config) (*adk.Runner, error) {
	return NewStreamingRunnerWithStore(ctx, cfg, CheckPointStoreFor(cfg))
}

// NewRunnerWithStore 与 NewRunner 相同, 但允许调用方传入共享的 CheckPointStore
// (CLI 要在审批流程正常结束后清理对应 checkpoint 文件)。
// token 预算按 cfg.TokenBudget 每轮独立计; 需要跨轮共用/读取用量时用 WithBudget 版本。
func NewRunnerWithStore(ctx context.Context, cfg config.Config, store adk.CheckPointStore) (*adk.Runner, error) {
	return newRunner(ctx, cfg, store, false, NewTokenBudget(cfg.TokenBudget))
}

// NewStreamingRunnerWithStore 是 NewStreamingRunner 的可注入 checkpoint store 版本。
func NewStreamingRunnerWithStore(ctx context.Context, cfg config.Config, store adk.CheckPointStore) (*adk.Runner, error) {
	return newRunner(ctx, cfg, store, true, NewTokenBudget(cfg.TokenBudget))
}

// NewStreamingRunnerWithBudget 与 NewStreamingRunnerWithStore 相同, 但使用外部传入的共享预算:
// CLI 每轮问答前 Reset、结束后读取 Used 打印用量。budget 为 nil 表示不限。
func NewStreamingRunnerWithBudget(ctx context.Context, cfg config.Config, store adk.CheckPointStore, budget *TokenBudget) (*adk.Runner, error) {
	return newRunner(ctx, cfg, store, true, budget)
}

func newRunner(ctx context.Context, cfg config.Config, store adk.CheckPointStore, streaming bool, budget *TokenBudget) (*adk.Runner, error) {
	chatModel, err := NewModel(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// 用预算装饰模型: 每次模型调用前检查额度、调用后按 usage 累加(流式在末帧记)。
	var m model.ToolCallingChatModel = chatModel
	if budget != nil {
		m = wrapModelWithBudget(m, budget)
	}
	fs := FileTools{Root: cfg.Root}
	a, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "eino-assistant",
		Description: "一个能读写项目文件、做精确计算、查时间与发布笔记的编程助手",
		Instruction: "你是一个简洁的编程助手。需要查项目文件、精确计算或查时间时调用工具; 拿到结果后再用中文回答。" +
			"写文件用 write_file, 发布笔记用 publish_note: 这两个工具有副作用, 执行前会暂停等待用户审批;" +
			"如果审批被拒绝, 如实说明没有执行, 不要反复重试同一操作。回答简短准确, 引用代码时指出文件名和行号。",
		Model:         m,
		MaxIterations: 8,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{
					NewCalculatorTool(),
					NewNowTool(),
					NewListFilesTool(fs),
					NewReadFileTool(fs),
					NewWriteFileTool(fs),
					NewPublishNoteTool(fs),
				},
				// 中间件顺序: 审批在最外层, 报错恢复在内层。
				// 写/发布类工具先中断等人工批准, 批准后才真正执行; 拒绝时直接返回说明, 不算错误。
				// 工具报错不中断 Agent, 而是变成 observation 交还模型自行调整。
				ToolCallMiddlewares: []compose.ToolMiddleware{
					RequireApproval("该工具会写入/发布工作区文件, 需要人工确认", "write_file", "publish_note"),
					RecoverToolError(),
				},
			},
		},
		// 框架内置指数退避 + 抖动重试(预算用尽不重试), 与手写 agentcore 的自定义重试形成对照。
		ModelRetryConfig: newModelRetryConfig(),
	})
	if err != nil {
		return nil, err
	}
	return adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           a,
		EnableStreaming: streaming,
		CheckPointStore: store,
	}), nil
}

// RecoverToolError 把工具执行错误转成可读文本回传给模型, 而不是中断整轮 Agent。
// 这对应手写 agentcore 里「工具报错不 return, 而是作为 observation 喂回模型」的设计。
func RecoverToolError() compose.ToolMiddleware {
	return compose.ToolMiddleware{
		Invokable: func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
			return func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
				out, err := next(ctx, in)
				if err != nil {
					// 中断信号(如等待人工审批)不是工具错误, 必须原样上抛, 否则 HITL 会被吞掉失效。
					if _, ok := compose.IsInterruptRerunError(err); ok {
						return nil, err
					}
					return &compose.ToolOutput{Result: "工具报错: " + err.Error() + " (请调整方案, 不要原样重试)"}, nil
				}
				return out, nil
			}
		},
	}
}

// ---------- 工具声明与实现 ----------

type calcInput struct {
	A  float64 `json:"a"`
	B  float64 `json:"b"`
	Op string  `json:"op"`
}

// NewCalculatorTool 返回精确算术工具。
func NewCalculatorTool() tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "calculator",
			Desc: "精确算术计算, 支持 + - * /; 遇到算式先拆成 a b op 再调用",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"a":  {Type: schema.Number, Desc: "左操作数", Required: true},
				"b":  {Type: schema.Number, Desc: "右操作数", Required: true},
				"op": {Type: schema.String, Desc: "运算符: + - * /", Required: true, Enum: []string{"+", "-", "*", "/"}},
			}),
		},
		func(_ context.Context, in calcInput) (string, error) {
			switch in.Op {
			case "+":
				return strconv.FormatFloat(in.A+in.B, 'f', -1, 64), nil
			case "-":
				return strconv.FormatFloat(in.A-in.B, 'f', -1, 64), nil
			case "*":
				return strconv.FormatFloat(in.A*in.B, 'f', -1, 64), nil
			case "/":
				if in.B == 0 {
					return "", errors.New("除数不能为 0")
				}
				return strconv.FormatFloat(in.A/in.B, 'f', -1, 64), nil
			default:
				return "", fmt.Errorf("不支持的运算符 %q", in.Op)
			}
		},
	)
}

// NewNowTool 返回当前时间工具。
func NewNowTool() tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{Name: "now", Desc: "获取当前日期和时间(含时区)"},
		func(_ context.Context, _ struct{}) (string, error) {
			return time.Now().Format(time.RFC3339), nil
		},
	)
}

// FileTools 持有文件工具的安全边界。
type FileTools struct {
	Root string
}

var blockedNames = map[string]bool{
	".git": true, ".env": true, ".workbuddy": true, ".agent": true,
	"node_modules": true, "vendor": true,
}

// safePath 只接受 Root 内的相对路径, 逐段检查黑名单。
func (f FileTools) safePath(rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", errors.New("路径必须是工作目录内的相对路径")
	}
	root, err := filepath.Abs(f.Root)
	if err != nil {
		return "", err
	}
	full, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	r, err := filepath.Rel(root, full)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", errors.New("禁止访问工作目录之外的路径")
	}
	for _, seg := range strings.Split(filepath.ToSlash(r), "/") {
		if isSensitiveName(seg) {
			return "", errors.New("禁止访问敏感文件或目录")
		}
	}
	return full, nil
}

// isSensitiveName 判断单个路径片段是否属于禁止访问的敏感文件/目录:
// .env 及其变体(.env.local / .env.production 等)、.git、.workbuddy 等。
func isSensitiveName(name string) bool {
	low := strings.ToLower(name)
	return blockedNames[low] || low == ".env" || strings.HasPrefix(low, ".env.") || strings.HasSuffix(low, ".env")
}

type listInput struct {
	Dir string `json:"dir"`
}

// NewListFilesTool 返回列目录工具。
func NewListFilesTool(fs FileTools) tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "list_files",
			Desc: "列出工作目录内某个目录的直接子项",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"dir": {Type: schema.String, Desc: "相对目录路径, 根目录用 ."},
			}),
		},
		func(_ context.Context, in listInput) (string, error) {
			full, err := fs.safePath(in.Dir)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(full)
			if err != nil {
				return "", err
			}
			var out []string
			for _, e := range entries {
				if isSensitiveName(e.Name()) {
					continue
				}
				if e.IsDir() {
					out = append(out, e.Name()+"/")
				} else {
					out = append(out, e.Name())
				}
			}
			if len(out) == 0 {
				return "(空目录)", nil
			}
			return strings.Join(out, "\n"), nil
		},
	)
}

type readInput struct {
	Path string `json:"path"`
}

// NewReadFileTool 返回带行号的只读文件工具, 单文件上限 64 KB。
func NewReadFileTool(fs FileTools) tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "read_file",
			Desc: "读取工作目录内的文本文件, 输出带行号的内容",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {Type: schema.String, Desc: "相对文件路径", Required: true},
			}),
		},
		func(_ context.Context, in readInput) (string, error) {
			full, err := fs.safePath(in.Path)
			if err != nil {
				return "", err
			}
			st, err := os.Stat(full)
			if err != nil {
				return "", err
			}
			if st.IsDir() {
				return "", errors.New("不能把目录当文件读, 请用 list_files")
			}
			if st.Size() > 64*1024 {
				return "", errors.New("文件超过 64 KB 限制")
			}
			raw, err := os.ReadFile(full)
			if err != nil {
				return "", err
			}
			lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
			for i := range lines {
				lines[i] = fmt.Sprintf("%4d | %s", i+1, lines[i])
			}
			return strings.Join(lines, "\n"), nil
		},
	)
}
