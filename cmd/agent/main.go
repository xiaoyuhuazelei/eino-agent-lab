// 命令 einoagent: 基于 Eino ADK 的交互式 Agent 与单次提问入口。
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"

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
	store := agent.CheckPointStoreFor(cfg)
	var runner *adk.Runner
	if mode == "deep" {
		runner, err = agent.NewDeepRunner(context.Background(), cfg)
	} else {
		runner, err = agent.NewRunnerWithStore(context.Background(), cfg, store)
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

	sc := newScanner(os.Stdin)
	approver := stdinApprover(sc)

	if len(args) > 0 {
		ask(runner, store, lf, cfg, mode, strings.Join(args, " "), approver)
		return
	}

	fmt.Printf("Eino Agent 已启动 (模式: %s), 工作目录: %s\n", mode, cfg.Root)
	if mode == "deep" {
		fmt.Println("多 Agent 模式: planner 负责拆任务, researcher 查文件, analyst 算数/查时间")
		fmt.Println("提示: 写文件/发布笔记的审批只在单 Agent 模式提供")
	}
	if lf.Enabled() {
		fmt.Println("远端 trace: Langfuse 已启用 →", lf.Host)
	} else {
		fmt.Println("远端 trace: 未配置 (设 LANGFUSE_HOST / LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY 可启用 Langfuse)")
	}
	fmt.Println("输入问题对话; 写文件/发布笔记会暂停等待审批(y 批准, 其他或回车拒绝); /trace 查看最近 trace 文件; /quit 退出")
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
		lastTrace = ask(runner, store, lf, cfg, mode, line, approver)
	}
}

func newScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	return sc
}

// stdinApprover 在终端打印待审批的工具调用, 读一行 y/yes/是/批准 才放行;
// 其余输入或 EOF 一律拒绝(安全默认)。
func stdinApprover(sc *bufio.Scanner) agent.Approver {
	return func(req agent.ApprovalRequest) bool {
		fmt.Printf("\n[审批] 工具 %s 请求执行\n", req.Tool)
		if req.Reason != "" {
			fmt.Println("       原因:", req.Reason)
		}
		fmt.Println("       参数:", truncateDisplay(req.Args, 400))
		fmt.Print("       允许执行? [y/N] ")
		if !sc.Scan() {
			fmt.Println("\n       (没有读到确认, 默认拒绝)")
			return false
		}
		ans := strings.ToLower(strings.TrimSpace(sc.Text()))
		ok := ans == "y" || ans == "yes" || ans == "是" || ans == "批准"
		if ok {
			fmt.Println("       → 已批准")
		} else {
			fmt.Println("       → 已拒绝")
		}
		return ok
	}
}

func truncateDisplay(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("…(共 %d 字符)", len(r))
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
// 会话中的写文件/发布类工具调用会中断并交给人审批, 批准后从 checkpoint 恢复继续执行。
func ask(runner *adk.Runner, store adk.CheckPointStore, lf *obs.Langfuse, cfg config.Config, mode, question string, approver agent.Approver) string {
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

	printed := false
	onMessage := func(text string) {
		if !printed {
			fmt.Print("助手> ")
			printed = true
		}
		fmt.Print(text)
	}
	res, runErr := agent.AskWithApproval(traceCtx, runner, store, "ask-"+id, question, approver, onMessage,
		adk.WithCallbacks(handlers...))
	answer := ""
	if res != nil {
		answer = res.Answer
	}
	if runErr != nil {
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Println("\n运行错误:", runErr)
	} else if !printed {
		fmt.Println("助手> (无文本回答)")
	}
	if res != nil && res.Interrupts > 0 {
		fmt.Printf("\n[审批] 共 %d 次: 批准 %d, 拒绝 %d", res.Interrupts, res.Approved, res.Rejected)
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
