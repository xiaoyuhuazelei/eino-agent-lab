package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 严重级别: P0 最高。模型偶尔会输出小写或别的词, 归一化时未知值降为 P2。
const (
	SevP0 = "P0"
	SevP1 = "P1"
	SevP2 = "P2"
)

// LLMFinding 是模型按约定 JSON 返回的单条问题。
type LLMFinding struct {
	Severity string `json:"severity"`
	Category string `json:"category"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Title    string `json:"title"`
	Evidence string `json:"evidence"`
	Impact   string `json:"impact"`
	Fix      string `json:"fix"`
}

// LLMResult 是模型最终输出的 JSON 对象。
type LLMResult struct {
	Summary  string       `json:"summary"`
	Findings []LLMFinding `json:"findings"`
}

// Finding 是合并静态检查与模型复核后的统一问题条目。
type Finding struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Category string `json:"category"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Title    string `json:"title"`
	Evidence string `json:"evidence,omitempty"`
	Impact   string `json:"impact,omitempty"`
	Fix      string `json:"fix"`
	Source   string `json:"source"`
}

// Report 是一次巡检的完整结果, 可直接渲染成 Markdown 整改清单。
type Report struct {
	GeneratedAt time.Time
	Target      string
	Model       string
	Summary     string
	Findings    []Finding
	Files       int
	Lines       int
	Baseline    []string // 确定性检查基线说明
	TraceFile   string
	Tokens      int
	DurationMs  int64
}

// ReportMeta 是 BuildReport 需要的运行期元信息(由 cmd/audit 提供)。
type ReportMeta struct {
	Model      string
	TraceFile  string
	Tokens     int
	DurationMs int64
	Now        time.Time
}

// ParseLLMResult 解析模型输出的 JSON, 容忍 markdown 代码围栏和前后夹杂少量说明文字;
// 同时归一化严重级别、类别、路径与行号。
func ParseLLMResult(raw string) (LLMResult, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return LLMResult{}, errors.New("模型回答为空, 无法解析 JSON")
	}
	candidates := []string{s}
	if unfenced := stripCodeFence(s); unfenced != s && unfenced != "" {
		candidates = append(candidates, unfenced)
	}
	for _, base := range append([]string{s}, candidates[1:]...) {
		if sub := braceSubstring(base); sub != "" && sub != base {
			candidates = append(candidates, sub)
		}
	}
	var lastErr error
	for _, cand := range candidates {
		var out LLMResult
		if err := json.Unmarshal([]byte(cand), &out); err != nil {
			lastErr = err
			continue
		}
		return normalizeLLMResult(out), nil
	}
	return LLMResult{}, fmt.Errorf("模型输出不是合法 JSON (%v); 前 200 字: %s", lastErr, shorten(s, 200))
}

// stripCodeFence 去掉 ```json ... ``` 围栏。
func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) < 2 {
		return s
	}
	lines = lines[1:]
	if n := len(lines); n > 0 && strings.HasPrefix(strings.TrimSpace(lines[n-1]), "```") {
		lines = lines[:n-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// braceSubstring 截取第一个 { 到最后一个 } 之间的内容(应对模型在 JSON 前加了一句说明)。
func braceSubstring(s string) string {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return ""
	}
	return strings.TrimSpace(s[i : j+1])
}

func normalizeLLMResult(in LLMResult) LLMResult {
	out := LLMResult{Summary: strings.TrimSpace(in.Summary), Findings: make([]LLMFinding, 0, len(in.Findings))}
	for _, f := range in.Findings {
		f.Severity = normalizeSeverity(f.Severity)
		f.Category = normalizeCategory(f.Category)
		f.File = normalizeRelPath(f.File)
		if f.Line < 0 {
			f.Line = 0
		}
		f.Title = strings.TrimSpace(f.Title)
		f.Evidence = strings.TrimSpace(f.Evidence)
		f.Impact = strings.TrimSpace(f.Impact)
		f.Fix = strings.TrimSpace(f.Fix)
		if f.Title == "" && f.File == "" {
			continue
		}
		out.Findings = append(out.Findings, f)
	}
	return out
}

func normalizeSeverity(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "P0", "CRITICAL", "HIGH", "严重":
		return SevP0
	case "P1", "MEDIUM", "IMPORTANT", "重要":
		return SevP1
	case "P2", "LOW", "MINOR", "一般":
		return SevP2
	default:
		return SevP2
	}
}

func normalizeCategory(s string) string {
	c := strings.ToLower(strings.TrimSpace(s))
	switch c {
	case "bug", "security", "style", "test", "design", "docs", "performance", "other":
		return c
	default:
		return "other"
	}
}

func normalizeRelPath(s string) string {
	p := strings.TrimSpace(strings.ReplaceAll(s, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	return p
}

// severityRank 越小越严重, 用于排序与去重时比较。
func severityRank(sev string) int {
	switch normalizeSeverity(sev) {
	case SevP0:
		return 0
	case SevP1:
		return 1
	default:
		return 2
	}
}

// SeverityCounts 统计三个级别的问题数量。
func SeverityCounts(findings []Finding) (p0, p1, p2 int) {
	for _, f := range findings {
		switch normalizeSeverity(f.Severity) {
		case SevP0:
			p0++
		case SevP1:
			p1++
		default:
			p2++
		}
	}
	return p0, p1, p2
}

// BuildReport 合并确定性检查(规则、gofmt、go vet)与模型复核结果:
// 同文件同位置的问题去重(保留级别更高或模型复核的那条), 按严重级别排序并编号 A-01…。
func BuildReport(scan *ScanResult, llm LLMResult, meta ReportMeta) *Report {
	if meta.Now.IsZero() {
		meta.Now = time.Now()
	}
	rep := &Report{
		GeneratedAt: meta.Now,
		Target:      scan.Target,
		Model:       meta.Model,
		Summary:     strings.TrimSpace(llm.Summary),
		Files:       len(scan.Files),
		Lines:       scan.Lines,
		TraceFile:   meta.TraceFile,
		Tokens:      meta.Tokens,
		DurationMs:  meta.DurationMs,
	}

	raw := make([]Finding, 0, len(scan.RuleHits)+len(scan.FormatFiles)+len(llm.Findings)+4)
	raw = append(raw, scan.RuleHits...)
	for _, f := range scan.FormatFiles {
		raw = append(raw, Finding{
			Severity: SevP2, Category: "style", File: normalizeRelPath(f),
			Title: "gofmt 未格式化", Evidence: "gofmt -l 列出该文件",
			Fix: "运行 gofmt -w " + f, Source: "gofmt",
		})
	}
	vetFindings, vetNotes := parseVetOutput(scan.VetOutput)
	raw = append(raw, vetFindings...)
	for _, f := range llm.Findings {
		raw = append(raw, Finding{
			Severity: normalizeSeverity(f.Severity),
			Category: normalizeCategory(f.Category),
			File:     normalizeRelPath(f.File),
			Line:     f.Line,
			Title:    f.Title,
			Evidence: f.Evidence,
			Impact:   f.Impact,
			Fix:      f.Fix,
			Source:   "模型复核",
		})
	}
	rep.Findings = dedupeAndSort(raw)

	if len(scan.FormatFiles) == 0 {
		rep.Baseline = append(rep.Baseline, "gofmt: 全部通过（`gofmt -l` 无输出）")
	} else {
		rep.Baseline = append(rep.Baseline, fmt.Sprintf("gofmt: %d 个文件未格式化（%s）", len(scan.FormatFiles), strings.Join(scan.FormatFiles, ", ")))
	}
	if strings.TrimSpace(scan.VetOutput) == "" {
		rep.Baseline = append(rep.Baseline, "go vet: 通过（无输出）")
	} else {
		note := fmt.Sprintf("go vet: 有输出（已解析为 %d 条问题）", len(vetFindings))
		if len(vetNotes) > 0 {
			note += "；其余输出: " + shorten(strings.Join(vetNotes, " | "), 300)
		}
		rep.Baseline = append(rep.Baseline, note)
	}
	rep.Baseline = append(rep.Baseline, fmt.Sprintf("内置规则扫描: 命中 %d 条（跳过 _test.go）", len(scan.RuleHits)))
	for _, w := range scan.Warnings {
		rep.Baseline = append(rep.Baseline, "警告: "+w)
	}
	if rep.Summary == "" {
		rep.Summary = "模型未给出总体评价"
	}
	return rep
}

var vetLineRe = regexp.MustCompile(`^(.+\.go):(\d+):([0-9]+:)?\s*(.+)$`)

// parseVetOutput 把 go vet 的「文件:行[:列]: 消息」解析成 Finding, 其余行作为备注保留。
func parseVetOutput(out string) ([]Finding, []string) {
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	var findings []Finding
	var notes []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			notes = append(notes, line)
			continue
		}
		m := vetLineRe.FindStringSubmatch(line)
		if m == nil {
			notes = append(notes, line)
			continue
		}
		lineNo, _ := strconv.Atoi(m[2])
		msg := strings.TrimSpace(m[4])
		findings = append(findings, Finding{
			Severity: SevP1,
			Category: "bug",
			File:     normalizeRelPath(m[1]),
			Line:     lineNo,
			Title:    "go vet: " + shorten(msg, 120),
			Evidence: msg,
			Fix:      "按 go vet 提示修复后重新运行 go vet 检查",
			Source:   "go vet",
		})
	}
	return findings, notes
}

// dedupeAndSort 按「文件+行号」去重并排序, 然后依次编号 A-01、A-02…
func dedupeAndSort(in []Finding) []Finding {
	merged := make([]Finding, 0, len(in))
	pos := make(map[string]int, len(in))
	for _, f := range in {
		f.Severity = normalizeSeverity(f.Severity)
		f.File = normalizeRelPath(f.File)
		f.Title = strings.TrimSpace(f.Title)
		if f.Title == "" {
			continue
		}
		key := ""
		if f.File != "" && f.Line > 0 {
			key = fmt.Sprintf("%s:%d", strings.ToLower(f.File), f.Line)
		}
		if key != "" {
			if idx, ok := pos[key]; ok {
				merged[idx] = pickBetterFinding(merged[idx], f)
				continue
			}
			pos[key] = len(merged)
		}
		merged = append(merged, f)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		ri, rj := severityRank(merged[i].Severity), severityRank(merged[j].Severity)
		if ri != rj {
			return ri < rj
		}
		if merged[i].File != merged[j].File {
			return merged[i].File < merged[j].File
		}
		if merged[i].Line != merged[j].Line {
			return merged[i].Line < merged[j].Line
		}
		return merged[i].Title < merged[j].Title
	})
	for i := range merged {
		merged[i].ID = fmt.Sprintf("A-%02d", i+1)
	}
	return merged
}

// pickBetterFinding 决定同一位置的两条问题保留哪条:
// 级别更高者优先; 同级别时模型复核的描述更完整, 优先保留, 但保留静态来源标记便于追溯。
func pickBetterFinding(old, next Finding) Finding {
	ro, rn := severityRank(old.Severity), severityRank(next.Severity)
	if rn < ro {
		return next
	}
	if rn > ro {
		return old
	}
	if old.Source != "模型复核" && next.Source == "模型复核" {
		merged := next
		merged.Source = old.Source + " + 模型复核"
		return merged
	}
	if old.Source == "模型复核" {
		return old
	}
	return next
}

// RenderMarkdown 把报告渲染成可读的整改清单(Markdown)。
func RenderMarkdown(r *Report) string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	p0, p1, p2 := SeverityCounts(r.Findings)
	target := r.Target
	if target == "" {
		target = "."
	}

	w("# 代码巡检整改清单\n\n")
	w("- 生成时间：%s\n", r.GeneratedAt.Format("2006-01-02 15:04:05"))
	w("- 巡检范围：`%s`（%d 个 Go 文件，%s 行）\n", target, r.Files, commaInt(r.Lines))
	if r.Model != "" {
		w("- 模型：`%s`\n", r.Model)
	}
	if r.Tokens > 0 || r.DurationMs > 0 || r.TraceFile != "" {
		w("- 本次开销：%s tokens，耗时 %s", commaInt(r.Tokens), formatDuration(r.DurationMs))
		if r.TraceFile != "" {
			w("，trace：`%s`", r.TraceFile)
		}
		w("\n")
	}
	w("\n**总体评价**：%s\n\n", oneLine(r.Summary))

	w("## 问题统计\n\n")
	w("| 级别 | 含义 | 数量 |\n|---|---|---:|\n")
	w("| P0 | 严重：安全漏洞、数据损坏、必然触发的崩溃 | %d |\n", p0)
	w("| P1 | 重要：明确 bug、可靠性隐患 | %d |\n", p1)
	w("| P2 | 一般：规范、可维护性、测试与文档 | %d |\n", p2)
	w("| 合计 |  | %d |\n\n", len(r.Findings))

	w("## 整改清单\n\n")
	if len(r.Findings) == 0 {
		w("未发现需要整改的问题（确定性检查与模型复核均无命中）。\n\n")
	} else {
		w("| 编号 | 级别 | 类别 | 位置 | 问题 | 整改建议 |\n|---|---|---|---|---|---|\n")
		for _, f := range r.Findings {
			w("| %s | %s | %s | `%s` | %s | %s |\n",
				f.ID, f.Severity, f.Category, location(f), mdCell(f.Title), mdCell(shorten(f.Fix, 90)))
		}
		w("\n## 逐条详情\n\n")
		for _, f := range r.Findings {
			w("### %s [%s] %s\n\n", f.ID, f.Severity, oneLine(f.Title))
			w("- **位置**：`%s`\n", location(f))
			w("- **类别**：%s\n", f.Category)
			w("- **来源**：%s\n", oneLine(f.Source))
			if f.Evidence != "" {
				w("- **证据**：%s\n", oneLine(f.Evidence))
			}
			if f.Impact != "" {
				w("- **影响**：%s\n", oneLine(f.Impact))
			}
			w("- **整改建议**：%s\n\n", oneLine(f.Fix))
		}
	}

	if len(r.Baseline) > 0 {
		w("## 确定性检查基线\n\n")
		for _, line := range r.Baseline {
			w("- %s\n", oneLine(line))
		}
		w("\n")
	}

	w("## 说明\n\n")
	w("- 本报告由 `cmd/audit` 生成：先执行 gofmt、go vet 与内置规则得到确定性线索，再由只读代码巡检 Agent 阅读源码复核。\n")
	w("- 模型结论需要人工确认后再整改；行号以生成本报告时的工作区为准。\n")
	return b.String()
}

func location(f Finding) string {
	if f.File == "" {
		return "（未给出文件）"
	}
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

// mdCell 转义 Markdown 表格单元格里的竖线与换行, 防止把表格撑坏。
func mdCell(s string) string {
	s = oneLine(s)
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

// oneLine 把多行文本压成一行, 用于表格/列表项展示。
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func shorten(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func commaInt(n int) string {
	if n < 0 {
		return "-" + commaInt(-n)
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	first := len(s) % 3
	if first > 0 {
		b.WriteString(s[:first])
	}
	for i := first; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	m := ms / 60_000
	s := (ms % 60_000) / 1000
	return fmt.Sprintf("%dm%02ds", m, s)
}

// DefaultReportPath 返回默认报告路径: notes/audit-<时间>.md。
func DefaultReportPath(now time.Time) string {
	return filepath.Join("notes", "audit-"+now.Format("20060102-150405")+".md")
}

// WriteReport 把 Markdown 写入 path(自动创建父目录)。
func WriteReport(path, content string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("报告路径不能为空")
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
