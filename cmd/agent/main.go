// 命令 einoagent: 基于 Eino ADK 的流式交互式 Agent 与单次提问入口。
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
	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/obs"
	"einoagent/session"
)

const (
	traceDir    = "traces"
	sessionsDir = "sessions"
	// 发给模型的历史预算: 最多 40 条、约 3.2 万字符; 会话文件本身保留全部记录。
	maxHistoryMessages = 40
	maxHistoryChars    = 32000
)

// cliOptions 是命令行解析结果。
type cliOptions struct {
	mode       string // single / deep
	sessionID  string // --session 显式指定
	sessionSet bool
	noSession  bool // --no-session: 交互模式也不读写会话文件
	showHelp   bool
	args       []string // 剩余参数拼成问题; 为空表示进入交互模式
}

func main() {
	opt := parseArgs(os.Args[1:])
	if opt.showHelp {
		printUsage()
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return
	}
	store := agent.CheckPointStoreFor(cfg)
	var runner *adk.Runner
	if opt.mode == "deep" {
		runner, err = agent.NewStreamingDeepRunner(context.Background(), cfg)
	} else {
		runner, err = agent.NewStreamingRunnerWithStore(context.Background(), cfg, store)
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
		Tags:        []string{"mode:" + opt.mode},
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

	interactive := len(opt.args) == 0
	// 交互循环与审批确认必须共用同一个 Scanner: 两个 Scanner 同时读 os.Stdin 会互相抢缓冲,
	// 管道输入时审批那一路会读到 EOF 而被误判为拒绝。
	input := newScanner(os.Stdin)
	a := &app{runner: runner, store: store, lf: lf, cfg: cfg, mode: opt.mode, approver: stdinApprover(input)}
	// 会话选择规则:
	//   - --no-session: 不持久化
	//   - --session <id>: 交互与单次问答都读写该会话(方便脚本/测试多轮)
	//   - 交互模式默认沿用 AGENT_SESSION_ID(默认 eino-agent-lab)持久化
	//   - 不带 --session 的单次问答保持无状态, 不污染会话历史
	if !opt.noSession {
		sessionID := ""
		switch {
		case opt.sessionSet:
			sessionID = opt.sessionID
		case interactive:
			sessionID = cfg.SessionID
		}
		if sessionID != "" {
			sess, sErr := session.NewStore(sessionsDir, sessionID)
			if sErr != nil {
				fmt.Println("会话初始化失败:", sErr)
				return
			}
			a.sess = sess
			if err := a.loadHistory(); err != nil {
				fmt.Fprintln(os.Stderr, "[警告] 读取会话历史失败, 将从空历史开始:", err)
			}
		}
	}

	if !interactive {
		a.ask(strings.Join(opt.args, " "))
		return
	}

	fmt.Printf("Eino Agent 已启动 (模式: %s, 流式输出已开启), 工作目录: %s\n", opt.mode, cfg.Root)
	if a.mode == "deep" {
		fmt.Println("多 Agent 模式: planner 负责拆任务, researcher 查文件, analyst 算数/查时间")
		fmt.Println("提示: 写文件/发布笔记的审批只在单 Agent 模式提供")
	}
	switch {
	case a.sess == nil:
		fmt.Println("会话记忆: 已禁用 (不读写 sessions/)")
	default:
		state := "新会话"
		if n := len(a.history); n > 0 {
			state = fmt.Sprintf("已载入 %d 条历史", n)
		}
		fmt.Printf("会话记忆: %s (%s, %s)\n", a.sess.ID(), state, a.sess.Path())
	}
	if lf.Enabled() {
		fmt.Println("远端 trace: Langfuse 已启用 →", lf.Host)
	} else {
		fmt.Println("远端 trace: 未配置 (设 LANGFUSE_HOST / LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY 可启用 Langfuse)")
	}
	fmt.Println("输入问题对话; 写文件/发布笔记会暂停等待审批(y 批准, 其他或回车拒绝); " +
		"/reset 清空会话记忆; /trace 最近 trace; /help 帮助; /quit 退出")

	sc := input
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
		case "/help":
			fmt.Println("命令: /reset 清空当前会话记忆; /trace 显示最近一次 trace 文件; /help 帮助; /quit 退出")
			continue
		case "/reset":
			if err := a.reset(); err != nil {
				fmt.Println("清空会话失败:", err)
			} else if a.sess != nil {
				fmt.Printf("已清空会话 %s 的记忆\n", a.sess.ID())
			} else {
				fmt.Println("已清空本轮内存中的对话记忆")
			}
			continue
		case "/trace":
			if a.lastTrace == "" {
				fmt.Println("本轮还没有 trace")
			} else {
				fmt.Println("最近 trace:", a.lastTrace)
			}
			continue
		}
		a.ask(line)
	}
}

func printUsage() {
	fmt.Print(`用法:
  agent [选项] [问题...]

带问题时执行单次问答并退出; 不带问题进入流式交互模式。

选项:
  --deep            多 Agent 协作模式 (planner 拆任务, researcher 查文件, analyst 算数/查时间)
  --session <id>    指定持久化会话 sessions/<id>.jsonl (重启后自动恢复上下文;
                    交互模式默认用 AGENT_SESSION_ID, 单次问答默认无状态)
  --no-session      禁用会话持久化 (交互模式每次启动都是空历史)
  -h, --help        显示本帮助

交互命令: /reset 清空会话记忆, /trace 最近 trace 文件, /help 帮助, /quit 退出
`)
}

// app 持有一次 CLI 运行需要的组件与当前会话状态。
type app struct {
	runner    *adk.Runner
	store     adk.CheckPointStore
	lf        *obs.Langfuse
	cfg       config.Config
	mode      string
	approver  agent.Approver
	sess      *session.Store // nil 表示不持久化
	history   []session.Message
	lastTrace string
}

// loadHistory 从会话文件恢复历史到内存。
func (a *app) loadHistory() error {
	if a.sess == nil {
		return nil
	}
	msgs, err := a.sess.Load()
	if err != nil {
		return err
	}
	a.history = msgs
	return nil
}

// reset 清空会话记忆(文件 + 内存)。
func (a *app) reset() error {
	if a.sess != nil {
		if err := a.sess.Clear(); err != nil {
			return err
		}
	}
	a.history = nil
	return nil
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

// parseArgs 解析 --deep/--session/--no-session/--help 等选项; 其余参数原样保留作为问题文本。
func parseArgs(args []string) cliOptions {
	opt := cliOptions{mode: "single"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--help" || a == "-h":
			opt.showHelp = true
		case a == "--deep" || a == "--mode=deep":
			opt.mode = "deep"
		case a == "--mode=core":
			opt.mode = "single"
		case a == "--mode" && i+1 < len(args):
			if args[i+1] == "deep" {
				opt.mode = "deep"
			} else {
				opt.mode = "single"
			}
			i++
		case a == "--session" && i+1 < len(args):
			opt.sessionID = args[i+1]
			opt.sessionSet = true
			i++
		case strings.HasPrefix(a, "--session="):
			opt.sessionID = strings.TrimPrefix(a, "--session=")
			opt.sessionSet = true
		case a == "--no-session":
			opt.noSession = true
		default:
			opt.args = append(opt.args, a)
		}
	}
	return opt
}

// buildMessages 把持久化历史(按预算裁剪)与本轮问题拼成发给模型的消息列表。
func buildMessages(history []session.Message, question string) []*schema.Message {
	trimmed := session.History(history, maxHistoryMessages, maxHistoryChars)
	msgs := make([]*schema.Message, 0, len(trimmed)+1)
	for _, m := range trimmed {
		if m.Role == session.RoleAssistant {
			msgs = append(msgs, schema.AssistantMessage(m.Content, nil))
		} else {
			msgs = append(msgs, schema.UserMessage(m.Content))
		}
	}
	return append(msgs, schema.UserMessage(question))
}

// ask 跑一轮问答: 流式打印回答; 本地 JSONL trace 始终记录, 启用 Langfuse 时并行上报一份可视化 trace。
// 成功且有回答时, 把本轮 user/assistant 追加进会话历史与 sessions/<id>.jsonl。
func (a *app) ask(question string) string {
	id := time.Now().Format("20060102-150405.000")
	rec, err := obs.NewRecorder(traceDir, id)
	if err != nil {
		fmt.Println("trace 初始化失败:", err)
		return ""
	}
	defer rec.Close()

	traceSession := a.cfg.SessionID
	if a.sess != nil {
		traceSession = a.sess.ID()
	}
	traceCtx := a.lf.StartTrace(context.Background(), "agent.ask", traceSession, "agent-cli", "mode:"+a.mode)
	handlers := []callbacks.Handler{rec.Handler()}
	if h := a.lf.Handler(); h != nil {
		handlers = append(handlers, h)
	}

	printed := false
	onMessage := func(text string) {
		if !printed {
			fmt.Print("助手> ")
			printed = true
		}
		fmt.Print(text) // 流式模式下是增量片段, 非流式是一条完整文本
	}
	msgs := buildMessages(a.history, question)
	res, runErr := agent.AskWithMessages(traceCtx, a.runner, a.store, "ask-"+id, msgs, a.approver, onMessage,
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
	// 成功且有回答才写入会话: 失败时不落盘, 用户重试即可, 避免留下半截对话
	if runErr == nil && strings.TrimSpace(answer) != "" {
		now := time.Now()
		added := []session.Message{
			{Role: session.RoleUser, Content: question, Time: now},
			{Role: session.RoleAssistant, Content: answer, Time: now},
		}
		a.history = append(a.history, added...)
		if a.sess != nil {
			if err := a.sess.Append(added...); err != nil {
				fmt.Fprintln(os.Stderr, "[警告] 会话保存失败:", err)
			} else {
				fmt.Printf("\n[会话] 已保存 %d 条 → %s", len(a.history), a.sess.Path())
			}
		}
	}
	a.lf.EndTrace(traceCtx, answer) // 写入根输出; 之后可 Flush

	s := rec.Summary()
	fmt.Printf("\n[trace] 模型调用 %d, 工具调用 %d, token %d, 耗时 %dms (%s/trace-%s.jsonl)\n",
		s.ModelCalls, s.ToolCalls, s.TotalTokens, s.DurationMs, traceDir, id)
	if a.lf.Enabled() {
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := a.lf.Flush(fctx); err != nil {
			fmt.Fprintln(os.Stderr, "[警告] Langfuse 上报未完成:", err)
		} else {
			fmt.Printf("[langfuse] 已上报 → %s\n", a.lf.Host)
		}
	}
	a.lastTrace = traceDir + "/trace-" + id + ".jsonl"
	return a.lastTrace
}
