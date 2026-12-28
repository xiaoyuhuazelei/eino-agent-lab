# `--parallel` 并发评测使用说明

`--parallel` 是 `cmd/eval` 的可选调速参数，用来控制**同时执行多少条评测用例**。默认是 `1`（串行），只有显式传入时才启用并发，因此它是一个 opt-in 旋钮，而不是无条件加速开关。

> 一句话结论：小批量调试用 `--parallel 2~4` 能把墙钟时间压到 1/2~1/3；全量 26 条在 OpenCode Go 端点下会撞 `429` 限流，**全量回归保持默认串行最稳**。

## 1. 快速上手

在项目根目录（`E:/WorkBuddy项目/AgentEino`）执行：

```bash
# 默认串行（不带 --parallel），与以前行为完全一致
go run ./cmd/eval

# 4 路并发跑 4 条指定用例，并生成 HTML 看板
go run ./cmd/eval --only calc-single,time-now,calc-chain,chitchat-no-tool --parallel 4 --html

# DeepAgents 2 路并发
go run ./cmd/eval --deep --only deep-delegate-calc,deep-delegate-time --parallel 2

# 等号写法、配合 JSON 输出
go run ./cmd/eval --parallel=3 --json
```

## 2. 参数规格

| 项目 | 说明 |
|---|---|
| 参数名 | `--parallel N` 或 `--parallel=N` |
| 取值范围 | `1 ~ 16`（常量 `eval.MaxParallel = 16`） |
| 默认值 | `1`（串行） |
| 空白处理 | 值会先 `strings.TrimSpace`，所以 `--parallel " 4 "` 合法 |
| 非法值 | 空值、`0`、负数、`>16`、小数、非数字 → 打印 `参数错误: --parallel 需要 1~16 的整数, 实际为 "..."` 并退出 `2` |
| 后跟另一个 flag | `--parallel --json` 不会把 `--json` 当成数值，而是按「缺值」报参数错误 |
| 生效位置 | `cmd/eval/main.go` 的 `parseArgs` + `parseParallel`，随后传给 `eval.WithParallel(parallel)` |

`parseArgs` 的取值规则：只有 `--parallel` 后面的下一个参数**不以 `-` 开头**时才被消费为值；`--parallel=N` 直接取等号后的串。

### 编程式调用

```go
report, err := eval.Run(ctx, runner, cases, "traces",
    eval.WithLangfuse(lf),
    eval.WithParallel(4),
)
```

库层的 `eval.WithParallel(n)` 与命令行校验略有不同：**静默归一化**而非报错——`n < 1` 按 `1` 处理，`n > eval.MaxParallel` 截断到 `16`。这样库调用者不会因边界值导致整轮评测失败。

## 3. 与其他参数组合

| 组合 | 效果 |
|---|---|
| `--only id1,id2 --parallel 2` | 只并发跑筛选出的用例；`--only` 无匹配时退出 `2` |
| `--deep --parallel 2` | DeepAgents 的 7 条用例并发执行，每条内部的子 Agent 委派仍是串行的 |
| `--html --parallel 4` | 看板标题多一个「4 路并发」徽章，总览显示墙钟耗时并在副标题标注用例累计耗时 |
| `--json --parallel 4` | JSON 报告里多出 `parallel` 与 `wall_ms` 字段 |
| `--parallel 4` 不带 `--html` | 只打印终端文本报告，同样显示墙钟与累计耗时 |

`--parallel` 与 `--html` 的相对顺序无所谓：`--parallel 4 --html`、`--html --parallel=4` 都能正确解析。

## 4. 输出与报告口径

并发启用后，终端首行与汇总行会明确标出并发路数和两种耗时：

```text
模式: single | 用例 4 条 | 并发 4
远端 trace: Langfuse 已启用 → https://jp.cloud.langfuse.com
评测 20261228-165650 | 通过 4/4 (100%) | token 7063 | 耗时 4744ms (用例累计 11822ms)
------------------------------------------------------------------------
[PASS] calc-single (单次精确计算) | 工具 [calculator] | token 1767 | 3446ms
...
```

两个耗时字段的区别（`eval.Report`）：

| 字段 | JSON key | 含义 |
|---|---|---|
| `WallMs` | `wall_ms` | 整轮评测从开始到结束的**墙钟时间**；并发时小于 `DurationMs` |
| `DurationMs` | `duration_ms` | 各条用例耗时**之和**；串行时约等于 `WallMs` |
| `Parallel` | `parallel` | 本轮并发路数（`1` 时 JSON 中省略） |
| `Results` | `results` | 结果数组，**顺序始终与用例定义一致**，不按完成先后排列 |

HTML 看板在 `Parallel > 1` 时于标题旁显示「N 路并发」徽章，并在总耗时卡片的副标题写 `并发 N 路 · 用例累计 X ms`；每张用例卡片仍显示该用例自己的耗时。

退出码不变：全部通过 `0`，有用例失败 `1`（**HTML 看板仍会先写出**方便复盘），参数/配置/初始化/执行错误 `2`。

## 5. 实现机制

```text
cmd/eval: parseParallel -> eval.WithParallel(n) -> eval.Run
                                                      │
                     ┌────────────────────────────────┴───────────────────────────┐
                     │ parallel <= 1: 顺序 for 循环                                 │
                     │ parallel >  1: sem := make(chan struct{}, n)                │
                     │                wg.Add(1); sem <- struct{}{}                 │
                     │                go func(i, c){ results[i] = runCase(...) }   │
                     │                wg.Wait()                                    │
                     └────────────────────────────────┬───────────────────────────┘
                                                      │
                      每条用例独立：obs.Recorder / 90s ctx / Langfuse trace / trace 文件
```

几个关键设计点：

1. **有界 worker 池**：用容量为 `n` 的 channel 当信号量，最多同时 `n` 个 goroutine 在跑，不会一次性把全部用例都发出去。
2. **结果顺序稳定**：每个 goroutine 只写 `results[i]`（构造时已按 `len(cases)` 分配），按下标写回，因此即使靠前的用例更晚完成，报告顺序仍与 `cases` 定义一致，且不需要额外加锁。
3. **每条用例完全隔离**：`runCase` 为每条用例单独创建 `obs.NewRecorder`、独立的 `90s` 超时 `context`、独立的 Langfuse trace（名称 `eval.<id>`），trace 文件名 `traces/trace-<runID>-<caseID>.jsonl` 互不冲突。
4. **并发安全依据**：ADK Runner 每次 `Query` 都新建执行上下文，`obs.Recorder` 与 Langfuse 回调内部有锁保护，checkpoint store 无共享可变状态，所以同一个 `*adk.Runner` 可以安全地被多条用例同时调用。
5. **错误处理**：底层初始化类错误通过 `sync.Once` 只记第一个 `firstErr`，`wg.Wait()` 后统一返回，命令行打印「评测执行失败:」并退出 `2`；单条用例的**断言失败或运行错误**不是致命错误，只写进该条 `CaseResult.Failures`，最终以退出码 `1` 体现。
6. **Langfuse 收尾**：所有用例完成后统一 `Flush`（15s 上限），`main()` 通过 `run()` 返回结果、`defer Shutdown` 仍能执行，不会丢远端 trace。

## 6. 真实模型实测（OpenCode Go `deepseek-v4.1-flash`）

| 场景 | 串行 | 并发 | 结果 |
|---|---:|---:|---|
| 4 条单 Agent 用例 | 11385ms | 4 路 **4744ms**（累计 11822ms） | 串行 4/4、并发 4/4 |
| DeepAgents 2 条（含子 Agent 委派） | — | 2 路 **9063ms**（累计 16572ms） | 2/2 |
| 全量 26 条 | **91399ms**，119407 tokens | 4 路 14651ms / 2 路 49861ms | 串行 26/26；并发 15/26、21/26 |

全量并发失败的用例原因均为上游 `429 Too Many Requests`；ADK 已按 `ModelRetryConfig` 做 3 次指数退避重试，重试耗尽后仍失败才记为运行错误。

## 7. 推荐用法与限制

- **小批量调试**：`--only ... --parallel 2~4` 最划算，4 条用例能省一半以上时间。
- **全量回归**：保持默认串行（`go run ./cmd/eval` 或加 `--html`），避免端点限流导致误报；如果换用配额更宽松的模型端点，可以逐步试 `--parallel 2`、`--parallel 4`。
- **路数不要盲目拉高**：`16` 是防打满端点的硬上限，而不是推荐值。并发倍率受限于模型服务商的 RPM/TPM 限速，超过阈值反而不稳定。
- **成本不受 `--parallel` 影响**：并发只改变时间，不改变总 token 消耗。`cmd/eval` 已显式关闭 CLI 的「每轮 5 万 token 预算」（`cfg.TokenBudget = 0`），避免 26 条用例共享一份额度跑到一半被拦；成本由单条 `max_tokens` 断言、单用例 `90s` 超时和 `MaxIterations: 8` 兜底。
- **单条用例超时固定 90s**：并发不会放宽这个上限；超时会被记成该条用例的 `运行错误`。

## 8. 常见错误排查

| 现象 | 原因 / 处理 |
|---|---|
| `参数错误: --parallel 需要 1~16 的整数, 实际为 ""` | 写了 `--parallel` 但没给值，或值被下一个 `--flag` 占掉；改成 `--parallel 4` |
| 全量并发出现多条 `运行错误: ... 429 Too Many Requests` | 端点限流，不是并发实现出错；去掉 `--parallel` 或降低路数重跑 |
| `耗时 4744ms (用例累计 11822ms)` 两个数字不一致 | 正常现象：前者是整轮墙钟时间，后者是各用例耗时之和，并发下前者明显小于后者 |
| 看板里用例顺序和 `--only` 给的顺序不同 | `--only` 只做筛选，输出始终按 `eval/cases.go` 中的用例定义顺序排列，与完成先后无关 |
| 单条用例在并发下 trace 缺失 | 检查 `traces/` 下 `trace-<runID>-<caseID>.jsonl`；每条用例的 trace 都是独立创建的，正常不会互相覆盖 |

## 9. 相关代码与测试

| 文件 | 职责 |
|---|---|
| `eval/eval.go` | `MaxParallel`、`WithParallel`、`Run` 的串行/并发两条路径、`runCase` |
| `cmd/eval/main.go` | `parseArgs`、`parseParallel`、`eval.WithParallel(parallel)`、终端与 HTML 输出 |
| `eval/parallel_test.go` | 假模型屏障验证「真并发」「倒序完成仍按定义顺序」「每条 trace 独立」；`WithParallel` 边界归一化 |
| `cmd/eval/main_test.go` | `TestParseArgs` 中的 `--parallel` 用例、`TestParseParallel` 边界值校验 |
| `eval/html_test.go` | 并发看板的「N 路并发」徽章、墙钟/累计耗时展示 |

验证命令：

```bash
gofmt -l .
go vet ./...
go test -count=1 ./...
go test -race -count=1 ./eval ./cmd/eval
```
