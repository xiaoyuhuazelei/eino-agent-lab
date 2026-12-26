// 命令 einoagent: 基于 Eino ADK 的流式交互式 Agent 与单次提问入口。
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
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
	// 单轮结束后等待 Langfuse 上报的上限: 正常几百毫秒; 超时通常是被取消的流还在后台收尾。
	langfuseFlushTimeout = 5 * time.Second
)

// cliOptions 是命令行解析结果。
type cliOptions struct {
	mode       string // single / deep
	sessionID  string // --session 显式指定
	sessionSet bool
	noSession  bool   // --no-session: 交互模式也不读写会话文件
	resume     bool   // --resume: 从 checkpoint 续跑被取消/中断的问答
	resumeID   string // --resume 后可选指定的 checkpoint ID; 空表示取最近一个
	budgetRaw  string // --budget 的原始值, 由 parseBudget 校验
	budgetSet  bool   // 命令行是否显式指定了 --budget
	showHelp   bool
	args       []string // 剩余参数拼成问题; 为空表示进入交互模式
}

// parseBudget 校验 --budget 的值: 非负整数(每轮 token 预算), 0 表示不限。
func parseBudget(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("--budget 需要非负整数(每轮 token 预算, 0 表示不限), 实际为 %q", raw)
	}
	return n, nil
}

func main() {
	opt := parseArgs(os.Args[1:])
	if opt.showHelp {
		printUsage()
		return
	}
	if opt.resume && len(opt.args) > 0 {
		fmt.Println("--resume 模式不接受新的问题参数; 用法: agent --resume [checkpoint-id]")
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return
	}
	if opt.budgetSet { // 命令行 --budget 覆盖环境变量 TOKEN_BUDGET / 默认值
		n, bErr := parseBudget(opt.budgetRaw)
		if bErr != nil {
			fmt.Println("参数错误:", bErr)
			return
		}
		cfg.TokenBudget = n
	}
	// token 预算: 本进程内每轮问答 Reset 一次; deep 模式下主 Agent 与子 Agent 共享它(合计用量)。
	budget := agent.NewTokenBudget(cfg.TokenBudget)
	store := agent.CheckPointStoreFor(cfg)

	// 续跑: 先确定要恢复的 checkpoint 与旁路元数据(原问题/模式/会话), 再按原模式重建 Runner。
	mode := opt.mode
	resumeID := ""
	var meta *pendingMeta
	if opt.resume {
		resumeID, err = resolveResumeID(store, opt.resumeID)
		if err != nil {
			fmt.Println("恢复失败:", err)
			return
		}
		meta, err = loadPendingMeta(store.Dir, resumeID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "[警告] 读取续跑元数据失败, 将直接按 checkpoint 续跑:", err)
			meta = nil
		}
		if meta != nil && meta.Mode != "" {
			mode = meta.Mode
		}
	}

	runner, err := buildRunner(context.Background(), cfg, store, mode, budget)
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
	var appRef *app
	if lf.Enabled() {
		// 进程退出前排空队列, 否则最后一条 trace 可能还没发出去。
		// 每轮问答结束已经 Flush 过; 一旦出现过被取消的流式问答, 回调层还挂着永远收不到 EOF 的
		// 流式收集协程, Shutdown 会卡到超时并打警告日志, 这种情况直接跳过收尾(进程退出即回收)。
		defer func() {
			if appRef != nil && appRef.canceledRun {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := lf.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				fmt.Fprintln(os.Stderr, "[警告] Langfuse 关闭时上报未完成:", err)
			}
		}()
	}

	// 交互循环与审批确认共用同一个后台行读取器: 两个 Scanner 同时读 os.Stdin 会互相抢缓冲;
	// 而且审批等待要用 select 响应 Ctrl+C, 不能阻塞在同步 Scan 上。
	a := &app{
		runner:        runner,
		store:         store,
		lf:            lf,
		cfg:           cfg,
		mode:          mode,
		budget:        budget,
		input:         startLineReader(os.Stdin),
		checkpointDir: store.Dir,
		exitCh:        make(chan struct{}),
	}
	appRef = a
	stopSignals := a.installSignalHandler()
	defer stopSignals()

	if opt.resume {
		// 续跑写回原会话: 默认用元数据里的会话 ID, --session 可覆盖, --no-session 禁用。
		if !opt.noSession {
			sessionID := ""
			switch {
			case opt.sessionSet:
				sessionID = opt.sessionID
			case meta != nil:
				sessionID = meta.SessionID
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
		a.resume(resumeID, meta)
		return
	}

	interactive := len(opt.args) == 0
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

	fmt.Printf("Eino Agent 已启动 (模式: %s, 流式输出已开启), 工作目录: %s\n", a.mode, cfg.Root)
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
	if a.budget != nil {
		fmt.Printf("token 预算: 每轮 %d tokens (模型调用前检查, 用尽即停; --budget 0 关闭, TOKEN_BUDGET 可配置)\n", a.budget.Limit())
	} else {
		fmt.Println("token 预算: 不限 (--budget <tokens> 或 TOKEN_BUDGET 可开启每轮上限)")
	}
	fmt.Println("输入问题对话; 写文件/发布笔记会暂停等待审批(y 批准, 其他或回车拒绝); " +
		"/reset 清空会话记忆; /trace 最近 trace; /help 帮助; /quit 退出")
	fmt.Println("提示: 问答进行中按 Ctrl+C 优雅取消并保留 checkpoint, 之后用 --resume 续跑")

	for {
		fmt.Print("\n你> ")
		select {
		case <-a.exitCh: // 空闲时 Ctrl+C: 正常退出, 走 defer 排空 Langfuse
			fmt.Println("\n再见")
			return
		case raw, ok := <-a.input.lines:
			if !ok {
				fmt.Println()
				return
			}
			line := strings.TrimSpace(raw)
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
}

func printUsage() {
	fmt.Print(`用法:
  agent [选项] [问题...]
  agent --resume [checkpoint-id]

带问题时执行单次问答并退出; 不带问题进入流式交互模式。
--resume 从被 Ctrl+C 取消/中断的 checkpoint 续跑(不带 ID 取最近一个),
自动恢复原问题、原模式, 成功后把这一轮问答写回原会话并清理 checkpoint。

选项:
  --deep              多 Agent 协作模式 (planner 拆任务, researcher 查文件, analyst 算数/查时间)
  --session <id>      指定持久化会话 sessions/<id>.jsonl (重启后自动恢复上下文;
                      交互模式默认用 AGENT_SESSION_ID, 单次问答默认无状态)
  --no-session        禁用会话持久化 (交互模式每次启动都是空历史)
  --resume [id]       续跑被取消/中断的问答 (省略 id 时取最近一个 checkpoint)
  --budget <tokens>   每轮问答的 token 预算(输入+输出合计), 默认 50000 (TOKEN_BUDGET),
                      用尽后停止继续调用模型; 0 表示不限
  -h, --help          显示本帮助

交互命令: /reset 清空会话记忆, /trace 最近 trace 文件, /help 帮助, /quit 退出
问答进行中按 Ctrl+C 优雅取消当前请求并保留 checkpoint, 空闲时按 Ctrl+C 退出。
`)
}

// app 持有一次 CLI 运行需要的组件与当前会话状态。
type app struct {
	runner        *adk.Runner
	store         adk.CheckPointStore
	lf            *obs.Langfuse
	cfg           config.Config
	mode          string
	budget        *agent.TokenBudget // nil 表示不限; 每轮问答 Reset, 结束后读取 Used
	input         *lineReader
	sess          *session.Store // nil 表示不持久化
	history       []session.Message
	lastTrace     string
	checkpointDir string // checkpoint 与 .meta.json 所在目录
	canceledRun   bool   // 本进程出现过被 Ctrl+C 取消的问答(决定退出时是否跳过 Langfuse Shutdown)

	mu       sync.Mutex
	active   *agent.RunControl // 正在运行的问答; 空闲时为 nil
	exitCh   chan struct{}     // 空闲时收到 Ctrl+C 关闭, 让主循环/单次问答退出
	exitOnce sync.Once
}

// buildRunner 按模式构建流式 Runner: deep 用多 Agent, 其他用带 checkpoint 存储的单 Agent。
// 两种模式都把外部传入的共享 token 预算交给模型层(每次模型调用前检查、调用后累加)。
func buildRunner(ctx context.Context, cfg config.Config, store adk.CheckPointStore, mode string, budget *agent.TokenBudget) (*adk.Runner, error) {
	if mode == "deep" {
		return agent.NewStreamingDeepRunnerWithBudget(ctx, cfg, budget)
	}
	return agent.NewStreamingRunnerWithBudget(ctx, cfg, store, budget)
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

// setActive/clearActive/currentRun 维护「当前是否有问答在跑」, 供 Ctrl+C 决定取消还是退出。
func (a *app) setActive(ctrl *agent.RunControl) {
	a.mu.Lock()
	a.active = ctrl
	a.mu.Unlock()
}

func (a *app) clearActive(ctrl *agent.RunControl) {
	a.mu.Lock()
	if a.active == ctrl {
		a.active = nil
	}
	a.mu.Unlock()
}

func (a *app) currentRun() *agent.RunControl {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active
}

func (a *app) requestExit() {
	a.exitOnce.Do(func() { close(a.exitCh) })
}

// installSignalHandler 统一处理 Ctrl+C:
//   - 问答进行中: 取消当前问答(ADK 优雅取消, 审批等待中也能醒来), 保留现场供 --resume;
//   - 空闲时: 标记退出, 让主循环正常返回(走 defer 排空 Langfuse 队列)。
func (a *app) installSignalHandler() func() {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-sigCh:
				if ctrl := a.currentRun(); ctrl != nil {
					if !ctrl.Canceled() {
						fmt.Println("\n[取消] 收到 Ctrl+C, 正在优雅取消当前请求 (现场会保留, 可用 --resume 续跑)…")
					}
					ctrl.Cancel()
					continue // 同一次问答里再按 Ctrl+C 不重复提示, 也不退出进程
				}
				a.requestExit()
				return
			}
		}
	}()
	return func() {
		signal.Stop(sigCh)
		close(stop)
		<-done
	}
}

// lineReader 把标准输入的后台逐行读取结果暴露成 channel:
// 交互循环与审批等待都可以用 select 等待下一行, 同时响应 Ctrl+C/退出信号。
type lineReader struct {
	lines <-chan string
}

func startLineReader(r io.Reader) *lineReader {
	ch := make(chan string)
	go func() {
		defer close(ch)
		sc := newScanner(r)
		for sc.Scan() {
			ch <- sc.Text()
		}
	}()
	return &lineReader{lines: ch}
}

func newScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	return sc
}

// newApprover 在终端打印待审批的工具调用, 读一行 y/yes/是/批准 才放行;
// 其余输入或 EOF 一律拒绝(安全默认)。等待输入期间若问答被取消, 立即返回且不算批准/拒绝。
func (a *app) newApprover(ctrl *agent.RunControl) agent.Approver {
	var canceled <-chan struct{}
	if ctrl != nil {
		canceled = ctrl.Done()
	}
	return func(req agent.ApprovalRequest) bool {
		fmt.Printf("\n[审批] 工具 %s 请求执行\n", req.Tool)
		if req.Reason != "" {
			fmt.Println("       原因:", req.Reason)
		}
		fmt.Println("       参数:", truncateDisplay(req.Args, 400))
		fmt.Print("       允许执行? [y/N] ")
		select {
		case <-canceled:
			fmt.Println("\n       (已取消, 本次审批未作决定)")
			return false
		case raw, ok := <-a.input.lines:
			if !ok {
				fmt.Println("\n       (没有读到确认, 默认拒绝)")
				return false
			}
			ans := strings.ToLower(strings.TrimSpace(raw))
			approved := ans == "y" || ans == "yes" || ans == "是" || ans == "批准"
			if approved {
				fmt.Println("       → 已批准")
			} else {
				fmt.Println("       → 已拒绝")
			}
			return approved
		}
	}
}

func truncateDisplay(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("…(共 %d 字符)", len(r))
}

// parseArgs 解析 --deep/--session/--no-session/--resume/--help 等选项; 其余参数原样保留作为问题文本。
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
		case a == "--budget":
			opt.budgetSet = true
			if i+1 < len(args) {
				opt.budgetRaw = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--budget="):
			opt.budgetSet = true
			opt.budgetRaw = strings.TrimPrefix(a, "--budget=")
		case a == "--resume":
			opt.resume = true
			// 只有下一个参数不是选项时才当作 checkpoint ID, 例如 --resume --no-session 不吞掉 --no-session
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opt.resumeID = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--resume="):
			opt.resume = true
			opt.resumeID = strings.TrimPrefix(a, "--resume=")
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
// 被 Ctrl+C 取消时返回错误链里的 ErrCanceled, 不写半截会话, checkpoint 与元数据保留供 --resume 续跑。
func (a *app) ask(question string) string {
	select {
	case <-a.exitCh: // 启动瞬间就收到了空闲态 Ctrl+C
		return ""
	default:
	}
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

	cpID := "ask-" + id
	sessionID := ""
	if a.sess != nil {
		sessionID = a.sess.ID()
	}
	// 先写旁路元数据: --resume 靠它恢复原问题/模式/会话; 写失败不影响本轮问答
	metaSaved := true
	if err := savePendingMeta(a.checkpointDir, pendingMeta{
		CheckpointID: cpID, Question: question, Mode: a.mode, SessionID: sessionID, CreatedAt: time.Now(),
	}); err != nil {
		metaSaved = false
		fmt.Fprintln(os.Stderr, "[警告] 保存续跑元数据失败 (本轮若被取消, --resume 将无法恢复原问题):", err)
	}

	ctrl := agent.NewRunControl()
	a.setActive(ctrl)
	defer a.clearActive(ctrl)
	a.budget.Reset() // 每轮问答独立计预算(上一轮的用量清零)

	msgs := buildMessages(a.history, question)
	res, runErr := agent.AskWithMessages(traceCtx, a.runner, a.store, cpID, msgs,
		a.newApprover(ctrl), onMessage, ctrl, adk.WithCallbacks(handlers...))
	// 执行已结束: 后面只剩 trace 收尾/打印, 此时再按 Ctrl+C 应视为退出而不是取消这轮已完成的问答
	a.clearActive(ctrl)
	canceled := errors.Is(runErr, agent.ErrCanceled)
	if canceled {
		a.canceledRun = true
	}
	answer := ""
	if res != nil {
		answer = res.Answer
	}

	switch {
	case canceled:
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Printf("\n[取消] 本轮已中断, checkpoint 已保留; 续跑: go run ./cmd/agent --resume %s\n", cpID)
	case errors.Is(runErr, agent.ErrBudgetExceeded):
		if !printed {
			fmt.Print("助手> ")
		}
		// 原始 runErr 带 ADK 的 NodeRunError 多行节点路径, 这里只打印预算相关的关键信息
		fmt.Printf("\n[预算] token 预算已用尽, 本轮提前终止 (已用 %d / 预算 %d tokens, 已停止继续调用模型)\n",
			a.budget.Used(), a.budget.Limit())
		fmt.Println("       可调大预算后重试: --budget <tokens> (或环境变量 TOKEN_BUDGET; 0 表示不限)")
	case runErr != nil:
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Println("\n运行错误:", runErr)
	default:
		if !printed {
			fmt.Println("助手> (无文本回答)")
		}
	}
	if res != nil && res.Interrupts > 0 {
		fmt.Printf("\n[审批] 共 %d 次: 批准 %d, 拒绝 %d", res.Interrupts, res.Approved, res.Rejected)
	}
	// 成功且有回答才写入会话: 失败/取消时不落盘, 避免留下半截对话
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
		if metaSaved {
			_ = deletePendingMeta(a.checkpointDir, cpID)
		}
	} else if metaSaved && !canceled && !checkpointExists(a.store, cpID) {
		// 非取消的失败且没有留下 checkpoint(例如启动前就失败): 元数据已无用
		_ = deletePendingMeta(a.checkpointDir, cpID)
	}
	a.finishTrace(rec, traceCtx, id, answer, canceled)
	return a.lastTrace
}

// resume 从 checkpoint 续跑一轮被取消/中断的问答: 恢复原问题与原模式的 Runner,
// 成功后把 user/assistant 写回原会话并清理 checkpoint 与元数据; 若再次取消则继续保留现场。
func (a *app) resume(cpID string, meta *pendingMeta) {
	id := time.Now().Format("20060102-150405.000")
	rec, err := obs.NewRecorder(traceDir, id)
	if err != nil {
		fmt.Println("trace 初始化失败:", err)
		return
	}
	defer rec.Close()

	question := ""
	traceSession := a.cfg.SessionID
	if a.sess != nil {
		traceSession = a.sess.ID()
	}
	if meta != nil {
		question = meta.Question
		if a.sess == nil && meta.SessionID != "" {
			traceSession = meta.SessionID
		}
	}
	traceCtx := a.lf.StartTrace(context.Background(), "agent.resume", traceSession, "agent-cli",
		"mode:"+a.mode, "resume:"+cpID)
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
		fmt.Print(text)
	}

	fmt.Printf("[恢复] checkpoint: %s (模式: %s)\n", cpID, a.mode)
	switch {
	case question != "":
		fmt.Printf("[恢复] 原问题: %s\n", truncateDisplay(question, 200))
	case meta == nil:
		fmt.Println("[恢复] 未找到旁路元数据, 直接按 checkpoint 状态续跑 (完成后不会自动写回会话)")
	}

	ctrl := agent.NewRunControl()
	a.setActive(ctrl)
	defer a.clearActive(ctrl)
	a.budget.Reset() // 续跑重新计预算(取消前的用量已随进程结束; 可用 --budget 调整)

	res, runErr := agent.ResumeWithApproval(traceCtx, a.runner, a.store, cpID,
		a.newApprover(ctrl), onMessage, ctrl, adk.WithCallbacks(handlers...))
	a.clearActive(ctrl) // 执行已结束, trace 收尾阶段再按 Ctrl+C 视为退出
	canceled := errors.Is(runErr, agent.ErrCanceled)
	if canceled {
		a.canceledRun = true
	}
	answer := ""
	if res != nil {
		answer = res.Answer
	}

	switch {
	case canceled:
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Printf("\n[取消] 续跑再次中断, checkpoint 仍保留; 再次续跑: go run ./cmd/agent --resume %s\n", cpID)
	case errors.Is(runErr, agent.ErrBudgetExceeded):
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Printf("\n[预算] 续跑时 token 预算已用尽, 提前终止 (已用 %d / 预算 %d tokens)\n",
			a.budget.Used(), a.budget.Limit())
		fmt.Println("       可调大预算再次续跑: --resume <id> --budget <tokens> (0 表示不限)")
	case runErr != nil:
		if !printed {
			fmt.Print("助手> ")
		}
		fmt.Println("\n恢复失败:", runErr)
	default:
		if !printed {
			fmt.Println("助手> (无文本回答)")
		}
	}
	if res != nil && res.Interrupts > 0 {
		fmt.Printf("\n[审批] 共 %d 次: 批准 %d, 拒绝 %d", res.Interrupts, res.Approved, res.Rejected)
	}
	if runErr == nil && !canceled {
		if strings.TrimSpace(answer) != "" && question != "" && a.sess != nil {
			now := time.Now()
			added := []session.Message{
				{Role: session.RoleUser, Content: question, Time: now},
				{Role: session.RoleAssistant, Content: answer, Time: now},
			}
			a.history = append(a.history, added...)
			if err := a.sess.Append(added...); err != nil {
				fmt.Fprintln(os.Stderr, "[警告] 会话保存失败:", err)
			} else {
				fmt.Printf("\n[会话] 已保存 %d 条 → %s", len(a.history), a.sess.Path())
			}
		}
		_ = deletePendingMeta(a.checkpointDir, cpID)
	} else if !canceled && !checkpointExists(a.store, cpID) {
		_ = deletePendingMeta(a.checkpointDir, cpID)
	}
	a.finishTrace(rec, traceCtx, id, answer, canceled)
}

// finishTrace 结束 trace、打印本轮统计并上报 Langfuse。
func (a *app) finishTrace(rec *obs.Recorder, traceCtx context.Context, id, answer string, canceled bool) {
	a.lf.EndTrace(traceCtx, answer) // 写入根输出; 之后可 Flush

	s := rec.Summary()
	fmt.Printf("\n[trace] 模型调用 %d, 工具调用 %d, token %d, 耗时 %dms (%s/trace-%s.jsonl)\n",
		s.ModelCalls, s.ToolCalls, s.TotalTokens, s.DurationMs, traceDir, id)
	if b := a.budget; b != nil {
		switch {
		case canceled:
			fmt.Printf("[预算] 本轮取消前已用 %d / %d tokens (续跑会重新计数)\n", b.Used(), b.Limit())
		case b.OverBudget():
			fmt.Printf("[预算] 已超出预算: 已用 %d / %d tokens (超出 %d)\n", b.Used(), b.Limit(), b.Used()-b.Limit())
		default:
			fmt.Printf("[预算] 已用 %d / %d tokens (剩余 %d)\n", b.Used(), b.Limit(), b.Remaining())
		}
	}
	if a.lf.Enabled() {
		if canceled {
			// 被取消的流式回调会一直挂在后台收尾, Flush 会等它收完才返回;
			// 不在这里阻塞用户回到输入提示, 本地 trace 已写入, 远端 trace 留给后续上报或放弃。
			fmt.Println("[langfuse] 本轮已取消, 不等待远端上报 (本地 trace 已写入)")
		} else {
			// 本进程出现过取消后, 后台可能还有收尾中的旧流, 缩短等待避免下一轮回答后卡住提示
			timeout := langfuseFlushTimeout
			if a.canceledRun {
				timeout = 2 * time.Second
			}
			fctx, cancel := context.WithTimeout(context.Background(), timeout)
			err := a.lf.Flush(fctx)
			cancel()
			switch {
			case err == nil:
				fmt.Printf("[langfuse] 已上报 → %s\n", a.lf.Host)
			case errors.Is(err, context.DeadlineExceeded):
				fmt.Fprintln(os.Stderr, "[langfuse] 远端上报等待超时(可能此前取消的流式请求还在收尾), 已跳过本次等待")
			default:
				fmt.Fprintln(os.Stderr, "[警告] Langfuse 上报未完成:", err)
			}
		}
	}
	a.lastTrace = traceDir + "/trace-" + id + ".jsonl"
}
