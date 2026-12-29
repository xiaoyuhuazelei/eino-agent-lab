// 命令 audit: 代码巡检 Agent 入口。
// 先跑确定性预检(gofmt / go vet / 内置规则), 再让只读 Agent 阅读源码复核, 输出 Markdown 整改清单。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/audit"
	"einoagent/config"
	"einoagent/obs"
)

const (
	traceDir            = "traces"
	defaultAuditBudget  = 150000 // 巡检要读多个文件, 默认预算比单轮问答(50000)更宽裕
	maxFindingsInTermal = 12     // 终端只预览前 12 条, 完整清单在报告文件里
)

// options 是解析后的命令行参数。
type options struct {
	path      string // --path 巡检子目录(相对工作区根), 默认 .
	out       string // --out 报告输出路径, 空则默认 notes/audit-<时间>.md
	budgetSet bool
	budgetRaw string // --budget 原始值
	failOn    string // --fail-on p0/p1/p2/none
	noStatic  bool   // --no-static 跳过 gofmt / go vet
	printOut  bool   // --print 同时把报告正文打印到终端
	showHelp  bool
}

func main() { os.Exit(run()) }

func run() int {
	opt, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Println("参数错误:", err)
		return 2
	}
	if opt.showHelp {
		printUsage()
		return 0
	}

	budgetLimit := defaultAuditBudget
	if opt.budgetSet {
		n, bErr := parseBudget(opt.budgetRaw)
		if bErr != nil {
			fmt.Println("参数错误:", bErr)
			return 2
		}
		budgetLimit = n
	}
	failOn, err := parseFailOn(opt.failOn)
	if err != nil {
		fmt.Println("参数错误:", err)
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return 2
	}

	start := time.Now()
	target := opt.path
	if target == "" {
		target = "."
	}
	scanRes, err := audit.Scan(context.Background(), cfg.Root, target, audit.ScanOptions{RunTools: !opt.noStatic})
	if err != nil {
		fmt.Println("巡检失败:", err)
		return 2
	}
	if len(scanRes.Files) == 0 {
		fmt.Printf("巡检失败: 范围 %q 内没有找到 Go 文件\n", scanRes.Target)
		return 2
	}
	fmt.Printf("[巡检] 范围 %s | Go 文件 %d 个, %d 行\n", scanRes.Target, len(scanRes.Files), scanRes.Lines)
	fmt.Printf("[预检] gofmt 未格式化 %d 个文件 | 内置规则命中 %d 条 | %s\n",
		len(scanRes.FormatFiles), len(scanRes.RuleHits), vetSummary(scanRes.VetOutput))

	id := "audit-" + time.Now().Format("20060102-150405.000")
	rec, err := obs.NewRecorder(traceDir, id)
	if err != nil {
		fmt.Println("trace 初始化失败:", err)
		return 2
	}
	defer rec.Close()

	// Langfuse 是第二路 trace 输出(可选): 未配齐 LANGFUSE_* 时返回 nil, 只写本地 JSONL。
	lf, err := obs.NewLangfuse(context.Background(), obs.LangfuseConfig{
		Host:        cfg.LangfuseHost,
		PublicKey:   cfg.LangfusePublicKey,
		SecretKey:   cfg.LangfuseSecretKey,
		ServiceName: "eino-agent-lab",
		Environment: "local",
		Tags:        []string{"audit", "path:" + scanRes.Target},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "[警告] Langfuse 初始化失败, 退回只写本地 JSONL:", err)
		lf = nil
	}
	defer func() {
		if !lf.Enabled() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := lf.Shutdown(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "[警告] Langfuse 关闭时上报未完成:", err)
		}
	}()

	ctx := context.Background()
	traceCtx := lf.StartTrace(ctx, "audit.code", "audit", "path:"+scanRes.Target)

	budget := agent.NewTokenBudget(budgetLimit)
	runner, err := agent.NewAuditRunner(ctx, cfg, budget)
	if err != nil {
		fmt.Println("初始化失败:", err)
		return 2
	}
	store := agent.CheckPointStoreFor(cfg)

	progress := callbacks.NewHandlerBuilder().
		OnStartFn(func(c context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			if info != nil && info.Component == components.ComponentOfTool {
				fmt.Printf("[巡检] 调用工具 %s\n", info.Name)
			}
			return c
		}).
		Build()
	handlers := []callbacks.Handler{rec.Handler(), progress}
	if h := lf.Handler(); h != nil {
		handlers = append(handlers, h)
	}

	// Ctrl+C 转成 ADK 优雅取消(RunControl), 不留半截报告。
	ctrl := agent.NewRunControl()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
			fmt.Println("\n[取消] 收到 Ctrl+C, 正在中断巡检…")
			ctrl.Cancel()
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(sigCh)
		close(done)
	}()

	prompt := audit.BuildPrompt(scanRes)
	fmt.Printf("[巡检] 调用模型 %s 复核 (预算 %d tokens; 只读工具 list_files/read_file/search_code)…\n", cfg.Model, budgetLimit)
	res, runErr := agent.AskWithMessages(traceCtx, runner, store, id,
		[]*schema.Message{schema.UserMessage(prompt)}, nil, nil, ctrl, adk.WithCallbacks(handlers...))
	switch {
	case ctrl.Canceled() || errors.Is(runErr, agent.ErrCanceled):
		fmt.Println("\n[取消] 巡检已中断, 未生成报告; 重新运行即可")
		return 130
	case errors.Is(runErr, agent.ErrBudgetExceeded):
		fmt.Printf("\n[预算] token 预算已用尽, 巡检提前终止 (已用 %d / 预算 %d tokens)\n", budget.Used(), budget.Limit())
		fmt.Println("       可调大预算后重试: --budget <tokens> (0 表示不限)")
		return 2
	case runErr != nil:
		fmt.Println("\n巡检失败:", runErr)
		return 2
	}
	answer := ""
	if res != nil {
		answer = res.Answer
	}

	llm, err := audit.ParseLLMResult(answer)
	if err != nil {
		rawPath := filepath.Join(traceDir, id+"-raw.txt")
		_ = os.WriteFile(rawPath, []byte(answer), 0o600)
		fmt.Println("\n[解析失败] 模型没有按约定输出 JSON:", err)
		fmt.Printf("       原始回答已保存 → %s\n", rawPath)
		return 2
	}
	lf.EndTrace(traceCtx, llm.Summary)

	summary := rec.Summary()
	wallMs := time.Since(start).Milliseconds()
	tracePath := traceDir + "/trace-" + id + ".jsonl"
	report := audit.BuildReport(scanRes, llm, audit.ReportMeta{
		Model:      cfg.Model,
		TraceFile:  tracePath,
		Tokens:     summary.TotalTokens,
		DurationMs: wallMs,
		Now:        time.Now(),
	})
	outPath := opt.out
	if outPath == "" {
		outPath = audit.DefaultReportPath(time.Now())
	}
	md := audit.RenderMarkdown(report)
	if err := audit.WriteReport(outPath, md); err != nil {
		fmt.Println("[报告] 写入失败:", err)
		return 2
	}
	if lf.Enabled() {
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		flushErr := lf.Flush(fctx)
		cancel()
		if flushErr != nil {
			fmt.Fprintln(os.Stderr, "[langfuse] 远端上报未完成:", flushErr)
		} else {
			fmt.Printf("[langfuse] 已上报 → %s\n", lf.Host)
		}
	}

	p0, p1, p2 := audit.SeverityCounts(report.Findings)
	fmt.Printf("\n[整改] 共 %d 条: P0 %d / P1 %d / P2 %d\n", len(report.Findings), p0, p1, p2)
	for i, f := range report.Findings {
		if i >= maxFindingsInTermal {
			fmt.Printf("  …其余 %d 条见报告\n", len(report.Findings)-maxFindingsInTermal)
			break
		}
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Printf("  %s [%s] %s %s\n", f.ID, f.Severity, loc, oneLine(f.Title))
	}
	fmt.Printf("[报告] 整改清单已写入 → %s\n", outPath)
	fmt.Printf("[trace] 模型调用 %d, 工具调用 %d, token %d, 耗时 %dms (%s)\n",
		summary.ModelCalls, summary.ToolCalls, summary.TotalTokens, wallMs, tracePath)
	if b := budget; b != nil {
		switch {
		case b.OverBudget():
			fmt.Printf("[预算] 已超出预算: 已用 %d / %d tokens (超出 %d)\n", b.Used(), b.Limit(), b.Used()-b.Limit())
		default:
			fmt.Printf("[预算] 已用 %d / %d tokens (剩余 %d)\n", b.Used(), b.Limit(), b.Remaining())
		}
	}
	if opt.printOut {
		fmt.Println()
		fmt.Println(md)
	}
	if failOn != "" && failOnTriggered(report.Findings, failOn) {
		fmt.Printf("[退出码] 发现达到 %s 及以上的问题 (--fail-on %s)\n", strings.ToUpper(failOn), failOn)
		return 1
	}
	return 0
}

func printUsage() {
	fmt.Print(`用法:
  audit [选项]

读取工作区 Go 代码: 先跑确定性预检(gofmt / go vet / 内置规则), 再由只读 Agent 复核,
输出 Markdown 整改清单。默认巡检整个工作区, 报告写到 notes/audit-<时间>.md。

选项:
  --path <dir>        只巡检工作区内的某个子目录 (默认 . 表示整个工作区)
  --out <file>        报告输出路径 (默认 notes/audit-YYYYMMDD-HHMMSS.md)
  --budget <tokens>   巡检 token 预算, 默认 150000; 0 表示不限
  --fail-on <level>   发现达到该级别的问题时退出码 1: p0 / p1 / p2 / none (默认 none)
  --no-static         跳过 gofmt 与 go vet (仍跑内置规则与模型复核)
  --print             写完报告后把 Markdown 正文也打印到终端
  -h, --help          显示本帮助

退出码: 0 成功; 1 达到 --fail-on 阈值; 2 参数/配置/执行错误; 130 被 Ctrl+C 中断
`)
}

// parseArgs 解析 audit 的命令行参数; 未识别的参数直接报错, 避免拼错 flag 被静默忽略。
func parseArgs(args []string) (options, error) {
	var opt options
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			opt.showHelp = true
		case a == "--no-static":
			opt.noStatic = true
		case a == "--print":
			opt.printOut = true
		case a == "--path":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return opt, errors.New("--path 需要一个目录参数, 例如 --path agent")
			}
			opt.path = args[i+1]
			i++
		case strings.HasPrefix(a, "--path="):
			opt.path = strings.TrimPrefix(a, "--path=")
			if strings.TrimSpace(opt.path) == "" {
				return opt, errors.New("--path 不能为空")
			}
		case a == "--out":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return opt, errors.New("--out 需要一个文件路径, 例如 --out notes/audit.md")
			}
			opt.out = args[i+1]
			i++
		case strings.HasPrefix(a, "--out="):
			opt.out = strings.TrimPrefix(a, "--out=")
			if strings.TrimSpace(opt.out) == "" {
				return opt, errors.New("--out 不能为空")
			}
		case a == "--budget":
			opt.budgetSet = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opt.budgetRaw = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--budget="):
			opt.budgetSet = true
			opt.budgetRaw = strings.TrimPrefix(a, "--budget=")
		case a == "--fail-on":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return opt, errors.New("--fail-on 需要级别 p0 / p1 / p2 / none")
			}
			opt.failOn = args[i+1]
			i++
		case strings.HasPrefix(a, "--fail-on="):
			opt.failOn = strings.TrimPrefix(a, "--fail-on=")
		default:
			return opt, fmt.Errorf("未识别的参数 %q (用 --help 查看用法)", a)
		}
	}
	return opt, nil
}

// parseBudget 校验 --budget: 非负整数(巡检 token 预算), 0 表示不限。
func parseBudget(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("--budget 需要非负整数(巡检 token 预算, 0 表示不限), 实际为 %q", raw)
	}
	return n, nil
}

// parseFailOn 归一化 --fail-on: p0 / p1 / p2, none 或空表示不按问题级别失败。
func parseFailOn(raw string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(raw)); s {
	case "", "none":
		return "", nil
	case "p0", "p1", "p2":
		return s, nil
	default:
		return "", fmt.Errorf("--fail-on 需要 p0 / p1 / p2 / none, 实际为 %q", raw)
	}
}

// failOnTriggered 判断问题清单里是否存在达到(或高于) failOn 级别的问题。
func failOnTriggered(findings []audit.Finding, failOn string) bool {
	rank := map[string]int{"p0": 0, "p1": 1, "p2": 2}
	threshold, ok := rank[strings.ToLower(strings.TrimSpace(failOn))]
	if !ok {
		return false
	}
	for _, f := range findings {
		if r, ok := rank[strings.ToLower(f.Severity)]; ok && r <= threshold {
			return true
		}
	}
	return false
}

func vetSummary(out string) string {
	if strings.TrimSpace(out) == "" {
		return "go vet 无输出"
	}
	lines := strings.Count(strings.TrimRight(strings.ReplaceAll(out, "\r\n", "\n"), "\n"), "\n") + 1
	return fmt.Sprintf("go vet 有输出 (%d 行, 已纳入报告)", lines)
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}
