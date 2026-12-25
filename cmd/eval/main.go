// 命令 eino-eval: 运行断言式评测集, 输出报告并落 trace。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/eval"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Println("配置错误:", err)
		os.Exit(2)
	}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		fmt.Println("初始化失败:", err)
		os.Exit(2)
	}
	report, err := eval.Run(context.Background(), runner, eval.DefaultCases(), "traces")
	if err != nil {
		fmt.Println("评测执行失败:", err)
		os.Exit(2)
	}
	printText(report)
	if len(os.Args) > 1 && os.Args[1] == "--json" {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
	}
	if report.Passed < report.Total {
		os.Exit(1)
	}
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
