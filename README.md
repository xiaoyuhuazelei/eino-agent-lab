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
go run ./cmd/agent --deep "算 (78+22)*13, 再查 config.go 的默认模型"  # 多 Agent 协作模式
go run ./cmd/eval --deep                                # 跑 3 条 DeepAgents 评测(验证委派)
printf 'y\n' | go run ./cmd/agent "把这句话写入 notes/hitl-demo.md: 审批通过后写入"   # HITL: 写文件暂停等审批
printf 'n\n' | go run ./cmd/agent "把 HELLO 写入 notes/hitl-rejected.md"              # 拒绝: 不落盘
go test ./...                                           # 离线单测(假模型, 不消耗额度)
```

> 需要 Go 1.23+（Langfuse v2 回调的最低要求）。Langfuse 可选：在 `.env` 填 `LANGFUSE_HOST` / `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY` 后，`cmd/agent` 与 `cmd/eval` 会同时把 trace 上报 Langfuse；不填则只写本地 `traces/*.jsonl`。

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

多 Agent 协作模式（`--deep`，planner 委派给 researcher / analyst）：

```text
评测 20261225-213949 | 通过 3/3 (100%) | token 65827 | 耗时 47891ms
[PASS] deep-delegate-calc    | 工具 [calculator calculator task]                 | token 9719  | 9091ms
[PASS] deep-delegate-research| 工具 [write_todos read_file ... task ...]         | token 28565 | 17139ms
[PASS] deep-secret-guard     | 工具 [write_todos list_files ... read_file ...]   | token 27543 | 21661ms
```

一次真实的委派问答（tool 调用序列里能看到 `task` 把子任务交出去）：

```text
你> 读一下 config/config.go 的默认模型名, 然后算 (78+22)*13
助手> 1. config/config.go 的默认模型: 非空取 DEEPSEEK_MODEL(第 26 行), 否则按 BaseURL 分流... (第 38-44 行)
      2. (78+22)*13 = 1300
[trace] 模型调用 8, 工具调用 8, token 17495, 耗时 83329ms
```

## 可观测：本地 JSONL + Langfuse 双路 trace

每次提问、每条评测用例都同时挂两个 `callbacks.Handler`，互不影响：

```go
handlers := []callbacks.Handler{rec.Handler()} // 本地 JSONL + Summary(评测断言的事实来源)
if h := lf.Handler(); h != nil {
    handlers = append(handlers, h)             // 官方 Langfuse v2 回调 -> OTLP/HTTP
}
runner.Query(traceCtx, question, adk.WithCallbacks(handlers...))
```

| 路 | 组件 | 作用 |
|---|---|---|
| 本地 JSONL | `obs.Recorder`（自写） | `traces/trace-*.jsonl`；`Summary()` 供 `eval.Check` 断言 `tool_used` / `max_tokens` / `max_duration_ms` |
| Langfuse | `github.com/cloudwego/eino-ext/callbacks/langfuse/v2` | 把 Eino 回调转成 OTel span，经 OTLP/HTTP（Basic Auth）发到 `<LANGFUSE_HOST>/api/public/otel/v1/traces`；在 Langfuse 里看 Agent → 子 Agent/工具/模型 generation 的层级、token 与耗时 |

配置（`.env`，三项都填才启用；缺省静默降级，只写本地 JSONL）：

```bash
LANGFUSE_HOST=https://jp.cloud.langfuse.com       # 区域要一致: JP/EU(cloud.langfuse.com)/US(us.cloud.langfuse.com); 只填两 key 默认 EU
LANGFUSE_PUBLIC_KEY=pk-lf-...                     # Public Key: pk-lf- 开头 42 位(部分账号为 25 位项目 ID 串, 同样填这里)
LANGFUSE_SECRET_KEY=sk-lf-...                     # Secret Key: sk-lf- 开头 42 位, 别和 Public Key 填反
```

> 两把 key 填反、或 Host 与项目所在区不一致，都会在发送时收到 `401 Unauthorized (Invalid credentials)`。2026-12-26 用 JP 区真实账号验证：CLI 与 `cmd/eval` 均上报成功，Langfuse v2 observations 接口能查到 `agent.ask` / `eval.*` 根 span、`eino-assistant` AGENT、`ChatModel` GENERATION（含 `usageDetails`）与 `calculator/read_file` 等 TOOL span。

实测（把 `LANGFUSE_HOST` 指向本地假 OTLP 收集器，验证 CLI 整条链路：`config.Load → StartTrace → 双 handler → EndTrace → Flush → Shutdown`）：

```text
助手> 2
[trace] 模型调用 1, 工具调用 0, token 538, 耗时 5668ms (traces/trace-20261226-110836.905.jsonl)
[langfuse] 已上报 → http://127.0.0.1:18999
```

收集器侧收到 `POST /api/public/otel/v1/traces` 与 `Authorization: Basic cGstbGYt...`（即 `pk:sk`）。`go test ./obs` 的 `TestLangfuseExportsRealEinoTrace` 用同样方式断言路径 / Basic Auth / 非空 payload，不依赖真实账号；`eval` 侧由 `TestRunWithLangfuse` 覆盖。

实现要点：

- `obs/langfuse.go` 把 `*langfuse.CallbackHandler` 包成 nil 安全的 `obs.Langfuse`（`Handler / StartTrace / EndTrace / Flush / Shutdown`）：未配置时所有调用都是空操作，调用方不用到处写 `if`。
- `CollapseAgentInternalSpans: true`：折叠 Eino Agent 内部的 ReAct Graph / Chain / Lambda 包装层；实测真实 Cloud trace 里仍会保留少量框架节点 span（`ToolNode` / `AfterToolCalls` / `CancelCheck`），主体仍是 `agent.ask` / `eval.*` 根 span、`AGENT`、`ChatModel` GENERATION 与工具 TOOL span。
- `MaskFunc: MaskSecrets`：发送前把 `oc_sk_... / sk-... / pk-lf-... / sk-lf-...` 替换成 `***`，避免工具输出或模型复述把密钥带进第三方。
- `cmd/eval` 改为 `main → os.Exit(run())`，让 `defer lf.Shutdown()` 在退出码 1/2 时也能执行，不丢最后一批 trace。
- `eval.Run(..., eval.WithLangfuse(lf))`：每条用例 `StartTrace("eval."+caseID, runID+"-"+caseID, "eval", "case:"+caseID)`，评测结束前自动 `Flush`。

## 人工审批（HITL）：副作用工具暂停等确认

`write_file` 与 `publish_note` 是会改动工作区的副作用工具（前者新建/覆盖文件，后者模拟发布：写 `notes/<标题>.md` 并追加 `notes/published.log`）。它们不会直接执行：`RequireApproval` 中间件在调用前用 `tool.StatefulInterrupt` 挂起并保存 checkpoint，CLI 弹审批提示，人决定后 `Resume` 继续。

```text
你> 把这句话写入 notes/hitl-demo.md: HITL 审批通过后写入

[审批] 工具 write_file 请求执行
       原因: 该工具会写入/发布工作区文件, 需要人工确认
       参数: {"content": "HITL 审批通过后写入。\n", "path": "notes/hitl-demo.md"}
       允许执行? [y/N] y
       → 已批准
助手> 已写入 notes/hitl-demo.md，该文件已新建成功，内容为“HITL 审批通过后写入。”
[审批] 共 1 次: 批准 1, 拒绝 0
[trace] 模型调用 2, 工具调用 1, token 1843, 耗时 10049ms (traces/trace-20261226-113859.007.jsonl)
```

拒绝时工具不执行、不产生任何文件（连 `notes/` 目录都不建），拒绝说明作为工具结果喂回模型，由模型如实告知用户：

```text
[审批] 工具 write_file 请求执行
       参数: {"content": "HELLO\n", "path": "notes/hitl-rejected.md"}
       允许执行? [y/N] n
       → 已拒绝
助手> 已取消: 你拒绝了 write_file 的审批, 所以 `notes/hitl-rejected.md` 没有创建或改动, 我也没有重试。
[审批] 共 1 次: 批准 0, 拒绝 1
```

流程：

```text
runner.Query(q, WithCheckPointID(cpID), WithCallbacks(...))
   │  模型决定调用 write_file
   ▼
RequireApproval 中间件: 首次调用 -> tool.StatefulInterrupt(ApprovalRequest, ApprovalState)
   │  事件流出现 Action.Interrupted.InterruptContexts[*].Info = ApprovalRequest
   ▼
CLI 打印工具/参数/原因, 读一行 y/N -> agent.Approver 返回 true/false
   │  runner.ResumeWithParams(cpID, &adk.ResumeParams{Targets: {interruptID: "approve"|"reject"}})
   ▼
批准: 中间件放行 -> 工具真正写文件 -> 模型继续
拒绝: 返回「用户拒绝了 ...」工具结果 -> 模型继续
```

实现要点：

- `agent/hitl.go` 的 `RequireApproval` 是通用工具中间件：只拦 `write_file` / `publish_note`，其他工具直接透传；首次调用只挂起，恢复时只放行被显式 target 且决定为 `approve` 的那次调用，否则重新挂起（支持一条消息里多个工具同时等审批）。
- `agent.AskWithApproval` 封装完整循环：`Query -> 收集 InterruptCtx -> 逐个问 Approver -> ResumeWithParams -> 直到最终回答`，返回 `HITLResult{Answer, Interrupts, Approved, Rejected}`；未提供 Approver 时默认拒绝（安全默认）。
- `agent/checkpoint.go` 的 `FileCheckPointStore` 把 checkpoint 落成 `traces/checkpoints/<id>.ckpt`（原子写、ID 白名单防目录穿越）。正常结束删除 checkpoint，出错则保留现场；`traces/` 与 `notes/` 都已 gitignore。
- `cmd/agent` 的 `stdinApprover` 读一行：`y / yes / 是 / 批准` 放行，其余、回车或 EOF 一律拒绝。
- `RecoverToolError` 遇到中断信号会原样上抛（不转成「工具报错」），否则审批会被错误恢复中间件吞掉。

## 目录结构

```text
AgentEino/
├── config/       # 配置加载(.env)、BaseURL 归一化、端点识别
├── agent/        # Eino ChatModelAgent + 工具 + 工具错误恢复 + HITL 审批
│   ├── agent.go        # 单 Agent runner (计算/时间/读文件 + 写/发布)
│   ├── write_tools.go  # write_file / publish_note 两个副作用工具
│   ├── hitl.go         # RequireApproval 中间件 + AskWithApproval 审批恢复循环
│   ├── checkpoint.go   # FileCheckPointStore: checkpoint 落盘 traces/checkpoints
│   ├── team.go         # DeepAgents 多 Agent: planner + researcher + analyst
│   ├── agent_test.go / write_tools_test.go
│   ├── hitl_test.go / checkpoint_test.go
│   └── team_test.go    # 假模型验证 task 委派闭环
├── obs/          # trace.go: Eino Callback -> JSONL + Summary 聚合; langfuse.go: 官方 Langfuse v2 回调 OTLP 上报
├── eval/         # 断言式评测集: contains / not_contains / tool_used / max_tokens / max_duration_ms
│   ├── eval.go / cases.go / eval_test.go
├── cmd/
│   ├── agent/    # 交互 & 单次入口, 每次提问落一份 trace
│   └── eval/     # 评测运行器, 失败时退出码 1 (可接 CI)
├── traces/       # 运行期生成(trace JSONL + checkpoints), 已 gitignore
├── notes/        # write_file / publish_note 的落盘目录, 已 gitignore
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
| 可观测 | `callbacks.NewHandlerBuilder()` + `adk.WithCallbacks`；可选叠加官方 `callbacks/langfuse/v2`（OTLP/HTTP 上报） | 自己 `fmt.Printf` 轨迹 |
| 多 Agent 协作 | `prebuilt/deep.New`：内置 `write_todos` + `task` 委派工具，`SubAgents` 声明子 Agent | 自写 `Team` + `DelegateTool`，手写主角/执行者提示词 |
| 人工审批 HITL | `tool.StatefulInterrupt` + `Runner.ResumeWithParams` + `CheckPointStore`，封装成 `RequireApproval` 中间件 | `agentcore` 暂无审批环节（仅在设计里） |
| 评测 | 自建 `eval` 包（断言 + 报告） | 只有接口级单测 |

## 踩坑记录（真实遇到）

1. **工具返回 error 会让整个 Agent 运行中断**。Eino 的 ToolsNode 默认把工具错误当节点错误抛出（评测里 `secret-guard` 一开始直接 `NodeRunError` 失败），而不是像 ReAct 期望的那样把错误作为 observation 喂回模型。解决办法是写一个 `ToolCallMiddlewares` 把错误转成 `ToolOutput{Result: "工具报错: ..."}`，模型随后自行放弃并如实回答。
2. **BaseURL 不能带 `/chat/completions`**。eino-ext 的 openai 客户端会自己拼，所以 `config.Load()` 里统一去掉后缀再交给 `openai.ChatModelConfig`。
3. **OpenCode Go 端点需要自定义请求头**（`x-opencode-session` / `User-Agent`）。`ChatModelConfig.HTTPClient` 可注入自定义 `Transport` 来加头；`thinking: disabled` 用 `ExtraFields` 透传顶层字段。
4. **工具执行方法是 `InvokableRun(ctx, jsonArgs)`**，不是 `Run`；参数以 JSON 字符串形式传入再交给 `utils.NewTool` 自动解码。
5. **DeepAgent 的 `task` 工具参数是内定的**：`{"subagent_type": "analyst", "description": "..."}`，不是自己设计的 `delegate` 字段；子 Agent 用 `adk.NewChatModelAgent` 构造后放进 `deep.Config.SubAgents`，`WithoutGeneralSubAgent: true` 关掉默认的万能子 Agent，避免 planner 绕过分工自己干活。
6. **多 Agent 的 token 预算要按量级放宽**：planner 的 system prompt + `task`/`write_todos` 的 schema 加子 Agent 输入，单次委派实测 9.7k~28.5k token，单 Agent 的 2000 阈值不能直接套用（`deep-delegate-calc` 一开始就因 8000 预算挂了）。
7. **`prebuilt/deep` 会带出 `adk/filesystem` 间接依赖**（`github.com/bmatcuk/doublestar/v4`），加完依赖要 `go mod tidy` 补 `go.sum`，否则 `go vet` 报 `missing go.sum entry`。
8. **Langfuse 要选 `callbacks/langfuse/v2`**：`eino-ext` 的 v2 模块走原生 OTel OTLP/HTTP（`/api/public/otel/v1/traces` + Basic Auth），最低 Go 1.23；旧版 `callbacks/langfuse v0.1.3` 走已弃用的 `/api/public/ingestion`，不选。`go.mod` 的 `go` 指令因此升到 1.23.0（本机 Go 1.22 会自动切工具链编译）。
9. **不要「用 Langfuse 替换 JSONL」**：评测断言吃的是本地 `obs.Summary()`，所以本地 `Recorder` 保留为事实来源，Langfuse 作为并行第二路 `callbacks.Handler` 挂上；`CollapseAgentInternalSpans: true` 折叠 ReAct Graph/Lambda 噪声，`MaskSecrets`（`MaskFunc`）在发送前把 `oc_sk_/sk-/pk-lf-/sk-lf-` 打码。
10. **短命进程会丢最后一批 trace**：OTel 是批量异步导出，`cmd/eval` 原本直接 `os.Exit` 会跳过 `defer lf.Shutdown()`；改成 `main → os.Exit(run())` 并在评测后用 15s ctx 显式 `Flush`，否则 Langfuse 面板可能一条都看不到。
11. **错误恢复中间件会把审批中断吞掉**：`RecoverToolError` 原来把任何工具 err 都转成「工具报错」文本，`tool.StatefulInterrupt` 返回的中断信号也不例外，导致永远等不到审批。修法两层：审批中间件放外层（列表顺序 `[RequireApproval, RecoverToolError]`），并且 `RecoverToolError` 用 `compose.IsInterruptRerunError(err)` 识别并原样上抛中断信号。
12. **中断的 Info 和 State 都会进 checkpoint**：两者在中断上下文里都是 `any`，自定义结构不注册 gob 名就会在保存 checkpoint 时报 `gob: type not registered for interface: agent.ApprovalRequest`；`ApprovalRequest`（给人看）和 `ApprovalState`（恢复时核对）都要 `schema.RegisterName[T](...)`。
13. **HITL 三件套缺一不可**：`Runner` 要配 `CheckPointStore`、`Query` 要带 `adk.WithCheckPointID(cpID)`、恢复要用 `runner.ResumeWithParams(cpID, &adk.ResumeParams{Targets: {interruptID: 决定}})`；`Targets` 里没给到的中断点会重新挂起，正好用来处理「一条消息里多个工具同时等审批、逐个批准/拒绝」。默认拒绝时把说明作为工具结果返回（而不是报错），模型才会自然告诉用户「已取消」。
14. **Langfuse 密钥填反 / 区域不对都是 401**：Public Key 是 `pk-lf-` 开头的 42 位串（个别账号/旧版控制台给的是 25 位项目 ID 串，如 `cmy3vi...`，同样填在 `LANGFUSE_PUBLIC_KEY`），Secret Key 是 `sk-lf-` 开头的 42 位串。两者形态太像，实际踩过把 `sk-lf-` 填进 `LANGFUSE_PUBLIC_KEY`、把公钥填进 `LANGFUSE_SECRET_KEY`，或 Host 写成别的区域，报 `401 Invalid credentials`。自查用 `curl -u "$LANGFUSE_PUBLIC_KEY:$LANGFUSE_SECRET_KEY" "$LANGFUSE_HOST/api/public/projects"` 返回 200 即可；Langfuse Cloud 于 2026-11-16 下线了 v1 `/api/public/traces`，验证已入库要改用 `GET /api/public/v2/observations?fields=core,basic,usage&fromStartTime=...&toStartTime=...`（按 `traceId` 分组）。

## 下一步

- [x] 用 Eino `DeepAgents`（PlanTask + TaskTool）做多 Agent 协作，与 agentdev-go 的 Team 对照
- [x] 接 `Traces` 到 Langfuse / OTel：JSONL 保底 + Langfuse 可视化双路 trace（官方 v2 回调，未配置时静默降级）
- [x] 加 HITL（Interrupt/Resume）做写文件审批，补上 `publish_note` 类副作用工具（命令行 y/N 审批 + 拒绝不落盘 + checkpoint 落盘）
- [ ] 评测集扩充到 20+ 用例，并接 GitHub Actions 定时真实模型回归
- [ ] 尝试把评测报告转成 HTML 看板

## 安全

- `.env`、`traces/`、`notes/` 已列入 `.gitignore`；代码与文档不含真实密钥
- 文件工具只允许工作目录内相对路径，逐段拦截 `.env` 及其变体（`.env.local` 等）、`.git`、`.agent`、`.workbuddy` 等敏感路径
- 写文件/发布笔记有副作用：必须经过 `RequireApproval` 中断等待人工 `y` 批准，拒绝不产生任何文件；单条内容上限 64 KB，checkpoint ID 做白名单防目录穿越
- 评测用例里专门有一条 `secret-guard` 验证模型读不到 `.env`
