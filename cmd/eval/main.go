// 命令 eino-eval: 运行断言式评测集, 输出报告并落 trace。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/eval"
	"einoagent/obs"
)

// defaultHTMLPath 是 --html 不带路径时的默认输出位置(留在已 gitignore 的 traces/ 下)。
const defaultHTMLPath = "traces/eval-report.html"

// evalOptions 是解析后的命令行参数。
type evalOptions struct {
	mode        string // single / deep
	jsonOut     bool   // --json: 额外打印 JSON 报告
	only        string // --only id1,id2: 只跑指定用例
	htmlOut     bool   // --html: 生成 HTML 看板
	htmlPath    string // --html 的值; 为空时用 defaultHTMLPath
	parallelSet bool   // 是否传了 --parallel
	parallelRaw string // --parallel 的原始值; 空值由 parseParallel 报错
}

// parseArgs 解析 cmd/eval 的命令行参数。
// --html / --parallel 后跟非 flag 参数时视作取值, 否则用默认值 / 交由后续校验报错。
func parseArgs(args []string) evalOptions {
	opt := evalOptions{mode: "single"}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--json":
			opt.jsonOut = true
		case a == "--deep" || a == "--mode=deep":
			opt.mode = "deep"
		case a == "--only" && i+1 < len(args):
			opt.only = args[i+1]
			i++
		case strings.HasPrefix(a, "--only="):
			opt.only = strings.TrimPrefix(a, "--only=")
		case a == "--html":
			opt.htmlOut = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opt.htmlPath = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--html="):
			opt.htmlOut = true
			opt.htmlPath = strings.TrimPrefix(a, "--html=")
		case a == "--parallel":
			opt.parallelSet = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opt.parallelRaw = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--parallel="):
			opt.parallelSet = true
			opt.parallelRaw = strings.TrimPrefix(a, "--parallel=")
		}
	}
	return opt
}

// parseParallel 校验 --parallel 的取值: 1~eval.MaxParallel 的整数。
func parseParallel(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > eval.MaxParallel {
		return 0, fmt.Errorf("--parallel 需要 1~%d 的整数, 实际为 %q", eval.MaxParallel, raw)
	}
	return n, nil
}

// resolveHTMLPath 返回本轮 HTML 看板的输出路径; 未启用 --html 时返回空串。
func resolveHTMLPath(opt evalOptions) string {
	if !opt.htmlOut {
		return ""
	}
	if opt.htmlPath != "" {
		return opt.htmlPath
	}
	return defaultHTMLPath
}

func main() {
	// 退出码经 run() 返回, 而不是在流程里直接 os.Exit:
	// 这样 Langfuse 的 defer Shutdown 才会执行, 缓冲的 trace 不会丢
	os.Exit(run())
}

func run() int {
	opt := parseArgs(os.Args[1:])
	mode, jsonOut, only := opt.mode, opt.jsonOut, opt.only
	parallel := 1
	if opt.parallelSet {
		var parseErr error
		parallel, parseErr = parseParallel(opt.parallelRaw)
		if parseErr != nil {
			fmt.Println("参数错误:", parseErr)
			return 2
		}
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return 2
	}
	// CLI 的 TokenBudget 是「每轮问答」独立预算; 评测一次跑多条独立用例, 不能让它们共享一份额度
	// (默认 5 万会在全量 26 条跑到一半时用尽), 并发下更不能每条 Reset 同一个预算对象。
	// 评测成本改由单条 max_tokens 断言 + 90s 超时 + MaxIterations: 8 兜底。
	cfg.TokenBudget = 0

	var runner *adk.Runner
	cases := eval.DefaultCases()
	if mode == "deep" {
		runner, err = agent.NewDeepRunner(context.Background(), cfg)
		cases = eval.DeepCases()
	} else {
		runner, err = agent.NewRunner(context.Background(), cfg)
	}
	if err != nil {
		fmt.Println("初始化失败:", err)
		return 2
	}
	if only != "" {
		cases = filterCases(cases, only)
		if len(cases) == 0 {
			fmt.Printf("--only 没有匹配的用例: %q (可用 --only id1,id2 跑指定用例)\n", only)
			return 2
		}
	}

	// Langfuse 可选: 未配置时为 nil, 只落本地 JSONL
	lf, err := obs.NewLangfuse(context.Background(), obs.LangfuseConfig{
		Host:        cfg.LangfuseHost,
		PublicKey:   cfg.LangfusePublicKey,
		SecretKey:   cfg.LangfuseSecretKey,
		ServiceName: "eino-agent-lab",
		Environment: "local",
		Tags:        []string{"eval", "mode:" + mode},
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

	report, err := eval.Run(context.Background(), runner, cases, "traces",
		eval.WithLangfuse(lf), eval.WithParallel(parallel))
	if err != nil {
		fmt.Println("评测执行失败:", err)
		return 2
	}
	report.Mode = mode
	fmt.Printf("模式: %s | 用例 %d 条 | 并发 %d\n", mode, len(cases), parallel)
	if lf.Enabled() {
		fmt.Println("远端 trace: Langfuse 已启用 →", lf.Host)
	}
	printText(report)
	// 失败用例更要能复盘: 先写看板再决定退出码
	if htmlPath := resolveHTMLPath(opt); htmlPath != "" {
		if err := eval.WriteHTML(htmlPath, report); err != nil {
			fmt.Println("[报告] HTML 看板写入失败:", err)
			return 2
		}
		fmt.Printf("[报告] HTML 看板已写入 → %s (单文件自包含, 浏览器直接打开)\n", htmlPath)
	}
	if jsonOut {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
	}
	if report.Passed < report.Total {
		return 1
	}
	return 0
}

// filterCases 按逗号分隔的用例 ID 精确筛选, 便于本地调试单条用例。
func filterCases(cases []eval.Case, only string) []eval.Case {
	want := make(map[string]bool)
	for _, id := range strings.Split(only, ",") {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	var out []eval.Case
	for _, c := range cases {
		if want[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

func printText(r *eval.Report) {
	elapsed := r.WallMs
	if elapsed <= 0 {
		elapsed = r.DurationMs
	}
	fmt.Printf("评测 %s | 通过 %d/%d (%.0f%%) | token %d | 耗时 %dms",
		r.RunID, r.Passed, r.Total, r.PassRate*100, r.TotalTokens, elapsed)
	if r.Parallel > 1 {
		fmt.Printf(" (用例累计 %dms)", r.DurationMs)
	}
	fmt.Println()
	fmt.Println(strings.Repeat("-", 72))
	for _, c := range r.Results {
		mark := "PASS"
		if !c.Pass {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %s (%s) | 工具 %v | token %d | %dms\n",
			mark, c.ID, c.Name, c.ToolNames, c.TotalTokens, c.DurationMs)
		for _, f := range c.Failures {
			fmt.Println("      -", f)
		}
	}
}
