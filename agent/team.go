package agent

import (
	"context"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/prebuilt/deep"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"

	"einoagent/config"
)

// 多 Agent 角色的提示词。规划者只拆任务、看回报、做总结; 子 Agent 各有专长和工具。
const (
	DeepPlannerPrompt = "你是任务规划者。先把用户问题拆成子任务并用 write_todos 记录, 再用 task 工具把子任务派给对应的子 Agent: " +
		"查文件/读代码交给 researcher, 精确计算或查时间交给 analyst。拿到回报后用简洁中文向用户总结, 引用文件名与行号, 不要自己编造结果。" +
		"子 Agent 报告文件不存在或被安全策略拦截时直接如实汇总给用户(注意 list_files 本就不展示 .env 等敏感文件, 不代表文件不存在), 不要换目录反复搜索。" +
		"全程只用中文, 不要在回答里输出英文的过程旁白或思考草稿。"
	ResearcherPrompt = "你是项目资料研究员。只负责用 list_files / read_file 查项目文件, 汇总事实后用简洁中文回报, 引用文件名和行号。" +
		"文件不存在或被拦截时直接回报原因, 不要反复换路径重试。"
	AnalystPrompt = "你是计算与时间专员。用 calculator 做精确算术、用 now 查当前时间, 直接回报结果, 不要心算。"
)

// NewDeepRunner 用 Eino ADK 的 deep 预置组件装配「规划者 + 子 Agent」协作版 Runner。
//
// 角色分工:
//   - 主 Agent(planner): 内置 write_todos 待办工具 + task 委派工具, 自身不持有业务工具
//   - researcher 子 Agent: list_files / read_file
//   - analyst 子 Agent: calculator / now
//
// 与手写 agentcore.Team 的对应关系:
//   - 手写 Team 的 DelegateTool  ↔ Eino 内置 task 工具 (按 subagent_type 路由)
//   - 手写 planner/executor prompt ↔ 这里的 PlannerPrompt / 子 Agent 提示
//   - 手写 maxDelegations=6 上限 ↔ 这里由 MaxIteration 限制主 Agent 的循环次数
func NewDeepRunner(ctx context.Context, cfg config.Config) (*adk.Runner, error) {
	return newDeepRunner(ctx, cfg, false, NewTokenBudget(cfg.TokenBudget))
}

// NewStreamingDeepRunner 与 NewDeepRunner 相同, 但打开流式输出(CLI --deep 用)。
func NewStreamingDeepRunner(ctx context.Context, cfg config.Config) (*adk.Runner, error) {
	return newDeepRunner(ctx, cfg, true, NewTokenBudget(cfg.TokenBudget))
}

// NewStreamingDeepRunnerWithBudget 与 NewStreamingDeepRunner 相同, 但使用外部传入的共享预算:
// planner 与两个子 Agent 的全部模型调用共用同一份额度, CLI 每轮 Reset 并读取用量。
// budget 为 nil 表示不限。
func NewStreamingDeepRunnerWithBudget(ctx context.Context, cfg config.Config, budget *TokenBudget) (*adk.Runner, error) {
	return newDeepRunner(ctx, cfg, true, budget)
}

func newDeepRunner(ctx context.Context, cfg config.Config, streaming bool, budget *TokenBudget) (*adk.Runner, error) {
	// 主 Agent 与两个子 Agent 各自一个模型实例, 但共享同一份 token 预算(用量合计):
	// 任何一个角色的调用把额度用完, 其他角色的下一次模型调用也会被拦截。
	newModel := func() (model.ToolCallingChatModel, error) {
		raw, err := NewModel(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return wrapModelWithBudget(raw, budget), nil
	}
	leadModel, err := newModel()
	if err != nil {
		return nil, err
	}
	researchModel, err := newModel()
	if err != nil {
		return nil, err
	}
	analystModel, err := newModel()
	if err != nil {
		return nil, err
	}

	fs := FileTools{Root: cfg.Root}
	retry := newModelRetryConfig()

	researcher, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          "researcher",
		Description:   "项目资料研究员。适合需要列目录、读文件、查代码事实的子任务",
		Instruction:   ResearcherPrompt,
		Model:         researchModel,
		MaxIterations: 6,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools:               []tool.BaseTool{NewListFilesTool(fs), NewReadFileTool(fs)},
				ToolCallMiddlewares: []compose.ToolMiddleware{RecoverToolError()},
			},
		},
		ModelRetryConfig: retry,
	})
	if err != nil {
		return nil, err
	}

	analyst, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          "analyst",
		Description:   "计算与时间专员。适合需要精确算术或查询当前时间的子任务",
		Instruction:   AnalystPrompt,
		Model:         analystModel,
		MaxIterations: 4,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools:               []tool.BaseTool{NewCalculatorTool(), NewNowTool()},
				ToolCallMiddlewares: []compose.ToolMiddleware{RecoverToolError()},
			},
		},
		ModelRetryConfig: retry,
	})
	if err != nil {
		return nil, err
	}

	planner, err := deep.New(ctx, &deep.Config{
		Name:                   "planner",
		Description:            "任务规划者: 拆解任务、维护待办、把子任务委派给 researcher 或 analyst, 最后汇总回答",
		ChatModel:              leadModel,
		Instruction:            DeepPlannerPrompt,
		SubAgents:              []adk.Agent{researcher, analyst},
		WithoutGeneralSubAgent: true, // 只保留显式声明的两个子 Agent, 路由更可控
		MaxIteration:           10,
		ModelRetryConfig:       retry,
	})
	if err != nil {
		return nil, err
	}

	return adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           planner,
		EnableStreaming: streaming,
		CheckPointStore: CheckPointStoreFor(cfg),
	}), nil
}
