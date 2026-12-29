package audit

import (
	"fmt"
	"strings"
)

const (
	promptMaxFiles   = 80
	promptMaxRuleHit = 20
	promptMaxVetRune = 3000
)

// BuildPrompt 把确定性预检结果整理成给巡检 Agent 的任务消息:
// 范围与文件清单、gofmt/规则/go vet 线索、阅读与输出要求。
func BuildPrompt(scan *ScanResult) string {
	target := scan.Target
	if target == "" {
		target = "."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "请对巡检范围 `%s` 的 Go 代码做一次只读巡检（共 %d 个 Go 文件，%d 行）。\n\n",
		target, len(scan.Files), scan.Lines)

	b.WriteString("## 确定性预检线索（程序已跑完，供参考）\n\n")
	if len(scan.FormatFiles) == 0 {
		b.WriteString("- gofmt：无未格式化文件\n")
	} else {
		fmt.Fprintf(&b, "- gofmt 未格式化：%s\n", strings.Join(scan.FormatFiles, ", "))
	}
	if len(scan.RuleHits) == 0 {
		b.WriteString("- 内置规则：无命中\n")
	} else {
		b.WriteString("- 内置规则命中：\n")
		for i, h := range scan.RuleHits {
			if i >= promptMaxRuleHit {
				fmt.Fprintf(&b, "  - …其余 %d 条略\n", len(scan.RuleHits)-promptMaxRuleHit)
				break
			}
			fmt.Fprintf(&b, "  - [%s] %s:%d %s\n", h.Severity, h.File, h.Line, h.Title)
		}
	}
	vet := strings.TrimSpace(scan.VetOutput)
	if vet == "" {
		b.WriteString("- go vet：无输出\n")
	} else {
		b.WriteString("- go vet 原始输出（可能已截断）：\n\n```text\n")
		b.WriteString(shorten(vet, promptMaxVetRune))
		b.WriteString("\n```\n")
	}
	for _, w := range scan.Warnings {
		fmt.Fprintf(&b, "- 预检警告：%s\n", w)
	}
	b.WriteString("\n## 巡检范围内的文件（相对工作区根）\n\n")
	for i, f := range scan.Files {
		if i >= promptMaxFiles {
			fmt.Fprintf(&b, "- …其余 %d 个文件略\n", len(scan.Files)-promptMaxFiles)
			break
		}
		fmt.Fprintf(&b, "- %s（%d 行）\n", f.Path, f.Lines)
	}

	b.WriteString("\n## 任务要求\n\n")
	b.WriteString("1. 先用 read_file / search_code 核实关键文件再做判断，不要只凭文件名或预检线索猜测。\n")
	b.WriteString("2. 预检已列出的 gofmt 格式问题不用重复报告；重点找预检覆盖不到的语义级 bug、安全风险与规范问题。\n")
	b.WriteString("3. 每条结论给出真实存在的相对路径与准确行号，并说明证据、影响与具体整改建议。\n")
	b.WriteString("4. 控制阅读量：程序限制单次巡检最多完整读取 6 个文件（约 96 KB），超出会被拒绝；第一轮最多并行读 3 个文件，把额度用在入口、核心逻辑、文件/网络/命令边界等最重要的文件上，需要定位时先用 search_code。\n")
	b.WriteString("5. 最多报告 12 条，按重要性排序；宁缺毋滥。\n")
	b.WriteString("6. 最终回答只输出约定的 JSON 对象，不要 markdown 围栏或额外文字。\n")
	return b.String()
}
