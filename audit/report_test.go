package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseLLMResult(t *testing.T) {
	raw := `{"summary":"整体不错","findings":[` +
		`{"severity":"p0","category":"Security","file":".\\agent\\x.go","line":12,"title":"硬编码密钥","evidence":"apiKey := \"...\"","impact":"泄漏","fix":"改环境变量"},` +
		`{"severity":"p1","category":"bug","file":"./a.go","line":-3,"title":"边界问题","evidence":"x","impact":"y","fix":"z"}]}`
	res, err := ParseLLMResult(raw)
	if err != nil {
		t.Fatalf("解析纯 JSON 失败: %v", err)
	}
	if res.Summary != "整体不错" || len(res.Findings) != 2 {
		t.Fatalf("解析结果不对: %+v", res)
	}
	f0 := res.Findings[0]
	if f0.Severity != "P0" || f0.Category != "security" || f0.File != "agent/x.go" {
		t.Errorf("归一化不对: %+v", f0)
	}
	if res.Findings[1].Line != 0 || res.Findings[1].Severity != "P1" || res.Findings[1].File != "a.go" {
		t.Errorf("负行号应归零, ./ 应去掉: %+v", res.Findings[1])
	}

	// 带解释文字 + markdown 围栏
	wrapped := "以下是巡检结果：\n```json\n{\"summary\":\"ok\",\"findings\":[{\"severity\":\"low\",\"title\":\"x\",\"file\":\"b.go\",\"line\":1,\"fix\":\"f\"}]}\n```\n希望有帮助"
	got, err := ParseLLMResult(wrapped)
	if err != nil {
		t.Fatalf("带围栏的输出应能解析: %v", err)
	}
	if len(got.Findings) != 1 || got.Findings[0].Severity != "P2" {
		t.Errorf("未知级别应降为 P2: %+v", got.Findings)
	}

	// 缺少标题与文件的条目被丢弃
	got2, err := ParseLLMResult(`{"summary":"s","findings":[{"severity":"P1"},{"severity":"P1","title":"keep","file":"a.go","line":2}]}`)
	if err != nil || len(got2.Findings) != 1 || got2.Findings[0].Title != "keep" {
		t.Errorf("空条目不应用当保留: %+v err=%v", got2, err)
	}

	for _, bad := range []string{"", "   ", "完全不是 JSON", "{broken"} {
		if _, err := ParseLLMResult(bad); err == nil {
			t.Errorf("ParseLLMResult(%q) 应报错", bad)
		}
	}
}

func TestBuildReportDedupeAndSort(t *testing.T) {
	scan := &ScanResult{
		Target:      "agent",
		Files:       []GoFile{{Path: "a.go", Lines: 10}, {Path: "b.go", Lines: 20}},
		Lines:       30,
		FormatFiles: []string{"b.go"},
		VetOutput:   "a.go:5:2: unreachable code",
		RuleHits: []Finding{
			{Severity: SevP1, Category: "bug", File: "a.go", Line: 10, Title: "默认 HTTP 客户端", Fix: "加超时", Source: "规则 http-default-client"},
		},
	}
	llm := LLMResult{Summary: "总体可控", Findings: []LLMFinding{
		{Severity: "p0", Category: "security", File: "a.go", Line: 10, Title: "硬编码密钥", Evidence: "x", Impact: "y", Fix: "改环境变量"},
		{Severity: "P2", Category: "style", File: "docs.md", Line: 0, Title: "缺少注释", Fix: "补注释"},
	}}
	now := time.Date(2026, 12, 29, 10, 5, 0, 0, time.Local)
	rep := BuildReport(scan, llm, ReportMeta{Model: "m", TraceFile: "traces/trace-audit-x.jsonl", Tokens: 1234, DurationMs: 5200, Now: now})
	if len(rep.Findings) != 4 {
		t.Fatalf("合并去重后应有 4 条, 实际 %d: %+v", len(rep.Findings), rep.Findings)
	}
	// P0 → P1(vet) → P2(b.go gofmt) → P2(docs.md)
	want := []struct {
		id, sev, file, source string
		line                  int
	}{
		{"A-01", SevP0, "a.go", "模型复核", 10},
		{"A-02", SevP1, "a.go", "go vet", 5},
		{"A-03", SevP2, "b.go", "gofmt", 0},
		{"A-04", SevP2, "docs.md", "模型复核", 0},
	}
	for i, w := range want {
		got := rep.Findings[i]
		if got.ID != w.id || got.Severity != w.sev || got.File != w.file || got.Source != w.source || got.Line != w.line {
			t.Errorf("第 %d 条不符合预期: %+v (want %+v)", i, got, w)
		}
	}
	p0, p1, p2 := SeverityCounts(rep.Findings)
	if p0 != 1 || p1 != 1 || p2 != 2 {
		t.Errorf("计数不对: P0=%d P1=%d P2=%d", p0, p1, p2)
	}
	if rep.Summary != "总体可控" || rep.Files != 2 || rep.Lines != 30 || rep.Tokens != 1234 {
		t.Errorf("报告元信息不对: %+v", rep)
	}
	baseline := strings.Join(rep.Baseline, "\n")
	for _, want := range []string{"gofmt: 1 个文件未格式化", "go vet: 有输出（已解析为 1 条问题）", "内置规则扫描: 命中 1 条"} {
		if !strings.Contains(baseline, want) {
			t.Errorf("基线缺少 %q:\n%s", want, baseline)
		}
	}
}

func TestBuildReportSameSeverityPrefersModel(t *testing.T) {
	scan := &ScanResult{
		Target: ".",
		Files:  []GoFile{{Path: "a.go", Lines: 1}},
		RuleHits: []Finding{
			{Severity: SevP2, Category: "style", File: "a.go", Line: 7, Title: "规则标题", Fix: "规则建议", Source: "规则 todo-comment"},
		},
	}
	llm := LLMResult{Findings: []LLMFinding{
		{Severity: "P2", Category: "style", File: "a.go", Line: 7, Title: "模型标题", Evidence: "e", Impact: "i", Fix: "模型建议"},
	}}
	rep := BuildReport(scan, llm, ReportMeta{Now: time.Now()})
	if len(rep.Findings) != 1 {
		t.Fatalf("同位置应去重为 1 条: %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Title != "模型标题" || f.Source != "规则 todo-comment + 模型复核" {
		t.Errorf("应保留模型描述并注明合并来源: %+v", f)
	}
	if rep.Summary == "" {
		t.Error("模型没给总结时应有默认文案")
	}
}

func TestRenderMarkdown(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 5, 0, 0, time.Local)
	rep := &Report{
		GeneratedAt: now,
		Target:      "agent",
		Model:       "deepseek-test",
		Summary:     "总体可控",
		Files:       12,
		Lines:       3456,
		TraceFile:   "traces/trace-audit-x.jsonl",
		Tokens:      12345,
		DurationMs:  5200,
		Findings: []Finding{
			{ID: "A-01", Severity: SevP1, Category: "bug", File: "agent/x.go", Line: 10, Title: "标题|带竖线", Evidence: "证据行\n第二行", Impact: "影响", Fix: "修复\n建议", Source: "模型复核"},
			{ID: "A-02", Severity: SevP2, Category: "style", File: "agent/y.go", Line: 0, Title: "规范问题", Fix: "改", Source: "gofmt"},
		},
		Baseline: []string{"gofmt: 全部通过（`gofmt -l` 无输出）", "go vet: 通过（无输出）"},
	}
	md := RenderMarkdown(rep)
	for _, want := range []string{
		"# 代码巡检整改清单",
		"2026-12-29 10:05:00",
		"巡检范围：`agent`（12 个 Go 文件，3,456 行）",
		"模型：`deepseek-test`",
		"12,345 tokens，耗时 5.2s",
		"**总体评价**：总体可控",
		"| P1 | 重要：明确 bug、可靠性隐患 | 1 |",
		"| 合计 |  | 2 |",
		"| A-01 | P1 | bug | `agent/x.go:10` | 标题\\|带竖线 | 修复 建议 |",
		"### A-01 [P1] 标题|带竖线",
		"- **证据**：证据行 第二行",
		"- **整改建议**：修复 建议",
		"| A-02 | P2 | style | `agent/y.go` | 规范问题 | 改 |",
		"## 确定性检查基线",
		"traces/trace-audit-x.jsonl",
		"`cmd/audit`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown 缺少 %q\n---\n%s", want, md)
		}
	}
	if strings.Contains(md, "标题|带竖线 |") {
		t.Error("表格单元格里的竖线应被转义")
	}

	empty := RenderMarkdown(&Report{GeneratedAt: now, Target: ".", Summary: "没有发现问题"})
	if !strings.Contains(empty, "未发现需要整改的问题") {
		t.Errorf("空清单应有明确说明:\n%s", empty)
	}
	if got := RenderMarkdown(nil); got != "" {
		t.Errorf("nil 报告应返回空串, 实际 %q", got)
	}
}

func TestWriteReportAndDefaultPath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "nested", "audit.md")
	if err := WriteReport(p, "# hello"); err != nil {
		t.Fatalf("写入报告失败: %v", err)
	}
	data, err := os.ReadFile(p)
	if err != nil || string(data) != "# hello" {
		t.Errorf("报告内容不对: %q err=%v", data, err)
	}
	if err := WriteReport("  ", "x"); err == nil {
		t.Error("空路径应报错")
	}
	now := time.Date(2026, 12, 29, 10, 5, 0, 0, time.Local)
	if got, want := DefaultReportPath(now), filepath.Join("notes", "audit-20261229-100500.md"); got != want {
		t.Errorf("默认路径应为 %q, 实际 %q", want, got)
	}
}

func TestBuildPrompt(t *testing.T) {
	files := make([]GoFile, 0, promptMaxFiles+2)
	for i := 0; i < promptMaxFiles+2; i++ {
		files = append(files, GoFile{Path: "f.go", Lines: i + 1})
	}
	scan := &ScanResult{
		Target:      "agent",
		Files:       files,
		Lines:       999,
		FormatFiles: []string{"x.go"},
		VetOutput:   "a.go:1:2: unreachable code",
		RuleHits: []Finding{
			{Severity: SevP1, File: "x.go", Line: 3, Title: "默认 HTTP 客户端"},
		},
		Warnings: []string{"go vet 超时"},
	}
	p := BuildPrompt(scan)
	for _, want := range []string{
		"巡检范围 `agent`",
		"共 82 个 Go 文件，999 行",
		"gofmt 未格式化：x.go",
		"[P1] x.go:3 默认 HTTP 客户端",
		"a.go:1:2: unreachable code",
		"预检警告：go vet 超时",
		"…其余 2 个文件略",
		"只读巡检",
		"最终回答只输出约定的 JSON 对象",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt 缺少 %q\n---\n%s", want, p)
		}
	}
}
