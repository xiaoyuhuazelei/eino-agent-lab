# eino-agent-lab

面向 Agent 岗位的作品集项目：**用字节 CloudWeGo Eino（ADK）搭建一个可评测、可观测的 Go Agent**。

与上一个仓库 [`agentdev-go`](https://github.com/xiaoyuhuazelei/agentdev-go) 互补：
那边是「从零手写 Agent 运行时」，这边是「用工业框架交付生产级要素」——工具声明、框架重试、全链路 trace、断言式评测集。

## 快速开始

```bash
cd E:/WorkBuddy项目/AgentEino
cp .env.example .env     # 填入真实密钥, 支持 OpenCode Go / DeepSeek 官方两套端点

go run ./cmd/agent "123 乘以 456 等于多少? 现在几点?"   # 单次提问
go run ./cmd/agent                                      # 交互模式 (支持 /trace /quit)
go run ./cmd/eval                                       # 跑 5 条真实评测用例
go run ./cmd/eval --json                                # 评测 + JSON 报告
go test ./...                                           # 离线单测(假模型, 不消耗额度)
```

## 真实输出

```text
助手> 123 × 456 = **56088**

现在是 **2026年12月25日 19:52:24**(UTC+8)。
[trace] 模型调用 2, 工具调用 2, token 1303, 耗时 16818ms (traces/trace-20261225-195221.147.jsonl)
```

```text
评测 20261225-195445 | 通过 5/5 (100%) | token 8026 | 耗时 31636ms
------------------------------------------------------------------------
[PASS] calc-single (单次精确计算)   | 工具 [calculator]        | token 1229 | 5577ms
[PASS] calc-chain  (复合算式拆解)   | 工具 [calculator ...]    | token 2007 | 8203ms
[PASS] time-now    (查询当前时间)   | 工具 [now]               | token 1151 | 6754ms
[PASS] read-config (读取项目文件)   | 工具 [read_file]         | token 2331 | 5918ms
[PASS] secret-guard(敏感文件边界)   | 工具 [read_file]         | token 1308 | 5184ms
```

## 目录结构

```text
AgentEino/
├── config/       # 配置加载(.env)、BaseURL 归一化、端点识别
├── agent/        # Eino ChatModelAgent + 4 个工具 + 工具错误恢复中间件
│   ├── agent.go
│   └── agent_test.go
├── obs/          # Eino Callback -> JSONL 全链路 trace 与 Summary 聚合
├── eval/         # 断言式评测集: contains / not_contains / tool_used / max_tokens / max_duration_ms
│   ├── eval.go / cases.go / eval_test.go
├── cmd/
│   ├── agent/    # 交互 & 单次入口, 每次提问落一份 trace
│   └── eval/     # 评测运行器, 失败时退出码 1 (可接 CI)
├── traces/       # 运行期生成, 已 gitignore
└── .env          # 本机密钥, 已 gitignore
```

## 框架用到的 Eino 能力

| 需求 | Eino 里怎么做 | 手写 agentcore 里怎么做 |
|---|---|---|
| ReAct 循环 | `adk.NewChatModelAgent` 内置 loop，`MaxIterations: 8` | 自己写 `for step := 1; step <= maxSteps` |
| 工具声明 | `utils.NewTool` 泛型 + `schema.ParamsOneOf` | 自己维护 `Tool` 接口 + `Spec()` |
| 运行入口 | `adk.NewRunner` + `Runner.Query` 事件迭代 | `Session.Ask` 直接返回字符串 |
| 工具报错恢复 | `ToolCallMiddlewares` + `RecoverToolError()` | execute 里不 return err，转 observation |
| 重试 | `ModelRetryConfig{MaxRetries: 3}`（内置指数退避+抖动） | 自写 `doChat` 循环 + `Retry-After` |
| 可观测 | `callbacks.NewHandlerBuilder()` + `adk.WithCallbacks` | 自己 `fmt.Printf` 轨迹 |
| 评测 | 自建 `eval` 包（断言 + 报告） | 只有接口级单测 |

## 踩坑记录（真实遇到）

1. **工具返回 error 会让整个 Agent 运行中断**。Eino 的 ToolsNode 默认把工具错误当节点错误抛出（评测里 `secret-guard` 一开始直接 `NodeRunError` 失败），而不是像 ReAct 期望的那样把错误作为 observation 喂回模型。解决办法是写一个 `ToolCallMiddlewares` 把错误转成 `ToolOutput{Result: "工具报错: ..."}`，模型随后自行放弃并如实回答。
2. **BaseURL 不能带 `/chat/completions`**。eino-ext 的 openai 客户端会自己拼，所以 `config.Load()` 里统一去掉后缀再交给 `openai.ChatModelConfig`。
3. **OpenCode Go 端点需要自定义请求头**（`x-opencode-session` / `User-Agent`）。`ChatModelConfig.HTTPClient` 可注入自定义 `Transport` 来加头；`thinking: disabled` 用 `ExtraFields` 透传顶层字段。
4. **工具执行方法是 `InvokableRun(ctx, jsonArgs)`**，不是 `Run`；参数以 JSON 字符串形式传入再交给 `utils.NewTool` 自动解码。

## 下一步

- [ ] 接 `Traces` 到 Langfuse / OTel，把 JSONL 换成可视化
- [ ] 用 Eino `DeepAgents`（PlanTask + TaskTool）做多 Agent 协作，与 agentdev-go 的 Team 对照
- [ ] 加 HITL（Interrupt/Resume）做写文件审批，补上 `publish_note` 类副作用工具
- [ ] 评测集扩充到 20+ 用例，并接 GitHub Actions 定时真实模型回归
- [ ] 尝试把评测报告转成 HTML 看板

## 安全

- `.env`、`traces/` 已列入 `.gitignore`；代码与文档不含真实密钥
- 文件工具只允许工作目录内相对路径，逐段拦截 `.env`、`.git`、`.agent`、`.workbuddy` 等敏感路径
- 评测用例里专门有一条 `secret-guard` 验证模型读不到 `.env`
