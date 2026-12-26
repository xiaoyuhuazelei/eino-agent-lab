// 命令 einoagent: 基于 Eino ADK 的交互式 Agent 与单次提问入口。
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/obs"
)

const traceDir = "traces"

func main() {
	mode, args := parseMode(os.Args[1:])

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return
	}
	var runner *adk.Runner
	if mode == "deep" {
		runner, err = agent.NewDeepRunner(context.Background(), cfg)
	} else {
		runner, err = agent.NewRunner(context.Background(), cfg)
	}
	if err != nil {
		fmt.Println("初始化失败:", err)
		return
	}

	// Langfuse 是第二路 trace 输出(可选): 未配齐 LANGFUSE_* 时返回 nil, 只写本地 JSONL
	lf, err := obs.NewLangfuse(context.Background(), obs.LangfuseConfig{
		Host:        cfg.LangfuseHost,
		PublicKey:   cfg.LangfusePublicKey,
		SecretKey:   cfg.LangfuseSecretKey,
		ServiceName: "eino-agent-lab",
		Environment: "local",
		Tags:        []string{"mode:" + mode},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "[警告] Langfuse 初始化失败, 退回只写本地 JSONL:", err)
		lf = nil
	}
	if lf.Enabled() {
		// 进程退出前排空队列, 否则最后一条 trace 可能还没发出去
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := lf.Shutdown(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "[警告] Langfuse 关闭时上报未完成:", err)
			}
		}()
	}

	if len(args) > 0 {
		ask(runner, lf, cfg, mode, strings.Join(args, " "))
		return
	}

	fmt.Printf("Eino Agent 已启动 (模式: %s), 工作目录: %s\n", mode, cfg.Root)
	if mode == "deep" {
		fmt.Println("多 Agent 模式: planner 负责拆任务, researcher 查文件, analyst 算数/查时间")
	}
	if lf.Enabled() {
		fmt.Println("远端 trace: Langfuse 已启用 →", lf.Host)
	} else {
		fmt.Println("远端 trace: 未配置 (设 LANGFUSE_HOST / LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY 可启用 Langfuse)")
	}
	fmt.Println("输入问题对话; /trace 查看最近 trace 文件; /quit 退出")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	lastTrace := ""
	for {
		fmt.Print("\n你> ")
		if !sc.Scan() {
			break
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		switch line {
		case "/quit", "/exit":
			fmt.Println("再见")
			return
		case "/trace":
			if lastTrace == "" {
				fmt.Println("本轮还没有 trace")
			} else {
				fmt.Println("最近 trace:", lastTrace)
			}
			continue
		}
		lastTrace = ask(runner, lf, cfg, mode, line)
	}
}

// parseMode 支持 `--deep` / `--mode=deep` / `--mode deep` 放在问题之前; 默认单 Agent 模式。
func parseMode(args []string) (string, []string) {
	mode := "single"
	for len(args) > 0 {
		switch {
		case args[0] == "--deep" || args[0] == "--mode=deep":
			mode, args = "deep", args[1:]
		case args[0] == "--mode=core":
			mode, args = "single", args[1:]
		case args[0] == "--mode" && len(args) > 1:
			if args[1] == "deep" {
				mode = "deep"
			}
			args = args[2:]
		default:
			return mode, args
		}
	}
	return mode, args
}

// ask 跑一轮问答: 本地 JSONL trace 始终记录; 若启用了 Langfuse, 同一次运行会并行上报一份可视化 trace。
// 两个 handler 都挂到 adk.WithCallbacks 上, 互不影响(本地 Recorder 仍是评测与 Summary 的事实来源)。
func ask(runner *adk.Runner, lf *obs.Langfuse, cfg config.Config, mode, question string) string {
	id := time.Now().Format("20060102-150405.000")
	rec, err := obs.NewRecorder(traceDir, id)
	if err != nil {
		fmt.Println("trace 初始化失败:", err)
		return ""
	}
	defer rec.Close()

	traceCtx := lf.StartTrace(context.Background(), "agent.ask", cfg.SessionID, "agent-cli", "mode:"+mode)
	handlers := []callbacks.Handler{rec.Handler()}
	if h := lf.Handler(); h != nil {
		handlers = append(handlers, h)
	}

	fmt.Print("助手> ")
	answer := ""
	iter := runner.Query(traceCtx, question, adk.WithCallbacks(handlers...))
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			fmt.Println("\n运行错误:", ev.Err)
			break
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		msg, err := ev.Output.MessageOutput.GetMessage()
		if err != nil || msg == nil {
			continue
		}
		if msg.Role == schema.Assistant && msg.Content != "" {
			fmt.Print(msg.Content)
			answer = msg.Content
		}
	}
	lf.EndTrace(traceCtx, answer) // 写入根输出; 之后可 Flush

	s := rec.Summary()
	fmt.Printf("\n[trace] 模型调用 %d, 工具调用 %d, token %d, 耗时 %dms (%s/trace-%s.jsonl)\n",
		s.ModelCalls, s.ToolCalls, s.TotalTokens, s.DurationMs, traceDir, id)
	if lf.Enabled() {
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := lf.Flush(fctx); err != nil {
			fmt.Fprintln(os.Stderr, "[警告] Langfuse 上报未完成:", err)
		} else {
			fmt.Printf("[langfuse] 已上报 → %s\n", lf.Host)
		}
	}
	return traceDir + "/trace-" + id + ".jsonl"
}
