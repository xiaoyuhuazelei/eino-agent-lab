// 命令 eino-eval: 运行断言式评测集, 输出报告并落 trace。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/eval"
	"einoagent/obs"
)

func main() {
	// 退出码经 run() 返回, 而不是在流程里直接 os.Exit:
	// 这样 Langfuse 的 defer Shutdown 才会执行, 缓冲的 trace 不会丢
	os.Exit(run())
}

func run() int {
	mode, jsonOut := "single", false
	for _, a := range os.Args[1:] {
		switch a {
		case "--json":
			jsonOut = true
		case "--deep", "--mode=deep":
			mode = "deep"
		}
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		return 2
	}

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

	report, err := eval.Run(context.Background(), runner, cases, "traces", eval.WithLangfuse(lf))
	if err != nil {
		fmt.Println("评测执行失败:", err)
		return 2
	}
	fmt.Printf("模式: %s | 用例 %d 条\n", mode, len(cases))
	if lf.Enabled() {
		fmt.Println("远端 trace: Langfuse 已启用 →", lf.Host)
	}
	printText(report)
	if jsonOut {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
	}
	if report.Passed < report.Total {
		return 1
	}
	return 0
}

func printText(r *eval.Report) {
	fmt.Printf("评测 %s | 通过 %d/%d (%.0f%%) | token %d | 耗时 %dms\n",
		r.RunID, r.Passed, r.Total, r.PassRate*100, r.TotalTokens, r.DurationMs)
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
