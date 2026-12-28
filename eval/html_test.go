package eval_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"einoagent/eval"
)

// TestRenderHTMLDashboard 覆盖看板核心内容: 总览数字、PASS/FAIL、失败原因、工具与 trace,
// 并确认没有外部资源(单文件自包含)以及模板未出现 ZgotmplZ 之类的转义失败标记。
func TestRenderHTMLDashboard(t *testing.T) {
	r := &eval.Report{
		RunID: "20261226-120000", Mode: "single",
		Total: 2, Passed: 1, PassRate: 0.5,
		DurationMs: 5234, TotalTokens: 1705,
		Results: []eval.CaseResult{
			{
				ID: "calc-single", Name: "单次精确计算", Question: "123 乘以 456 等于多少?",
				Pass: true, Answer: "123 × 456 = 56088", DurationMs: 2600, TotalTokens: 1234,
				ToolNames: []string{"calculator"},
				TraceFile: "traces/trace-20261226-120000-calc-single.jsonl",
			},
			{
				ID: "evil-case", Name: "失败样例", Question: "1 加 1 等于几?",
				Pass: false, Answer: "答案是 3", Failures: []string{`答案应包含 "2"`},
				DurationMs: 2634, TotalTokens: 471, ToolNames: []string{"now", "read_file"},
				TraceFile: "traces/trace-20261226-120000-evil-case.jsonl",
			},
		},
	}
	out, err := eval.RenderHTML(r)
	if err != nil {
		t.Fatalf("渲染 HTML 失败: %v", err)
	}
	s := string(out)

	mustContain := []string{
		"<!DOCTYPE html>",
		`lang="zh-CN"`,
		"20261226-120000",
		"single",
		"50%",
		"通过 1 / 2 条",
		"1 条失败",
		"1,705",
		"1,234",
		"5.2s",
		"calc-single",
		"单次精确计算",
		"56088",
		"calculator",
		"evil-case",
		"失败样例",
		"失败原因",
		`答案应包含 &#34;2&#34;`,
		`data-status="pass"`,
		`data-status="fail"`,
		">PASS<",
		">FAIL<",
		"traces/trace-20261226-120000-calc-single.jsonl",
		"traces/trace-20261226-120000-evil-case.jsonl",
		"仅失败",
		"prefers-color-scheme: dark",
	}
	for _, want := range mustContain {
		if !strings.Contains(s, want) {
			t.Errorf("HTML 看板缺少 %q", want)
		}
	}

	// 单文件自包含: 不出现外链脚本/样式/字体, 也不引用 http(s)
	for _, banned := range []string{"<script src", "<link ", "http://", "https://", "ZgotmplZ", "NaN"} {
		if strings.Contains(s, banned) {
			t.Errorf("HTML 看板不应包含 %q", banned)
		}
	}

	// 有失败时不能显示「全部通过」
	if strings.Contains(s, "全部通过") {
		t.Error("存在失败用例时不应显示「全部通过」")
	}
}

// TestRenderHTMLEscapesUntrustedContent 确认问题/答案/失败原因/名称里的 HTML 与引号都被转义,
// 不会在页面里形成可执行标签或属性注入。
func TestRenderHTMLEscapesUntrustedContent(t *testing.T) {
	payloadName := `<script>alert("x")</script>`
	payloadQuestion := `引号 " ' <b> 以及 "><svg onload=alert(2)>`
	payloadAnswer := `<img src=x onerror=alert(1)> & Done`
	payloadFailure := `答案应包含 "<iframe src=javascript:alert(3)>"`
	r := &eval.Report{
		RunID: "20261226-130000", Total: 1, Passed: 0,
		Results: []eval.CaseResult{{
			ID: "xss", Name: payloadName, Question: payloadQuestion, Answer: payloadAnswer,
			Failures: []string{payloadFailure}, TraceFile: `traces/evil".jsonl`,
		}},
	}
	out, err := eval.RenderHTML(r)
	if err != nil {
		t.Fatalf("渲染 HTML 失败: %v", err)
	}
	s := string(out)

	for _, raw := range []string{
		`<script>alert("x")</script>`,
		`<b>`,
		`<svg onload=alert(2)>`,
		`<img src=x onerror=alert(1)>`,
		`<iframe src=javascript:alert(3)>`,
	} {
		if strings.Contains(s, raw) {
			t.Errorf("未转义的原始标签/载荷出现在 HTML 中: %q", raw)
		}
	}
	for _, escaped := range []string{
		`&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;`,
		`&lt;b&gt;`,
		`&lt;svg onload=alert(2)&gt;`,
		`&lt;img src=x onerror=alert(1)&gt;`,
		`&lt;iframe src=javascript:alert(3)&gt;`,
		`&amp; Done`,
	} {
		if !strings.Contains(s, escaped) {
			t.Errorf("HTML 中应出现转义后的内容 %q", escaped)
		}
	}
	if strings.Contains(s, "ZgotmplZ") {
		t.Error("模板出现 ZgotmplZ, 说明属性/样式上下文转义失败")
	}
}

// TestRenderHTMLAllPass 全部通过时应显示 100% / 全部通过, 且没有 fail 状态行。
func TestRenderHTMLAllPass(t *testing.T) {
	r := &eval.Report{
		RunID: "20261226-121751", Mode: "deep", Total: 3, Passed: 3, PassRate: 1,
		DurationMs: 73_425, TotalTokens: 133_501,
		Results: []eval.CaseResult{
			{ID: "c1", Name: "用例一", Pass: true, Answer: "ok", ToolNames: []string{"calculator"}, DurationMs: 1200, TotalTokens: 800},
			{ID: "c2", Name: "用例二", Pass: true, Answer: "ok", DurationMs: 900, TotalTokens: 700},
			{ID: "c3", Name: "用例三", Pass: true, Answer: "ok", DurationMs: 1200, TotalTokens: 900},
		},
	}
	out, err := eval.RenderHTML(r)
	if err != nil {
		t.Fatalf("渲染 HTML 失败: %v", err)
	}
	s := string(out)
	for _, want := range []string{"全部通过", "100%", "通过 3 / 3 条", "133,501", "1m13s", "deep", "无工具调用"} {
		if !strings.Contains(s, want) {
			t.Errorf("全部通过的看板缺少 %q", want)
		}
	}
	for _, banned := range []string{`data-status="fail"`, ">FAIL<", "条失败"} {
		if strings.Contains(s, banned) {
			t.Errorf("全部通过的看板不应包含 %q", banned)
		}
	}
}

// TestRenderHTMLEmptyReport 空报告(无用例)不能除零或出现 NaN/格式化错误。
func TestRenderHTMLEmptyReport(t *testing.T) {
	out, err := eval.RenderHTML(&eval.Report{})
	if err != nil {
		t.Fatalf("空报告渲染不应报错: %v", err)
	}
	s := string(out)
	for _, want := range []string{"<!DOCTYPE html>", "暂无数据", "通过 0 / 0 条", "没有匹配的用例"} {
		if !strings.Contains(s, want) {
			t.Errorf("空报告看板缺少 %q", want)
		}
	}
	for _, banned := range []string{"NaN", "ZgotmplZ", "%!"} {
		if strings.Contains(s, banned) {
			t.Errorf("空报告看板不应包含 %q", banned)
		}
	}
	if _, err := eval.RenderHTML(nil); err == nil {
		t.Error("nil 报告应返回错误")
	}
}

// TestRenderHTMLParallel 并发评测时总耗时展示墙钟时间, 并在副标题解释与累计耗时的区别。
func TestRenderHTMLParallel(t *testing.T) {
	r := &eval.Report{
		RunID: "20261226-163000", Mode: "single", Parallel: 4,
		Total: 2, Passed: 2, PassRate: 1,
		DurationMs: 10_000, WallMs: 4_000, TotalTokens: 3_446,
		Results: []eval.CaseResult{
			{ID: "c1", Name: "用例一", Pass: true, Answer: "ok", DurationMs: 3500, TotalTokens: 1700},
			{ID: "c2", Name: "用例二", Pass: true, Answer: "ok", DurationMs: 6500, TotalTokens: 1746},
		},
	}
	out, err := eval.RenderHTML(r)
	if err != nil {
		t.Fatalf("渲染 HTML 失败: %v", err)
	}
	s := string(out)
	for _, want := range []string{
		"4 路并发",
		"4.0s",
		"并发 4 路 · 用例累计 10.0s (10,000 ms)",
		"3,446",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("并发看板缺少 %q", want)
		}
	}
}

// TestWriteHTML 写入时自动创建父目录, 文件内容与 RenderHTML 一致; 空路径拒绝。
func TestWriteHTML(t *testing.T) {
	r := &eval.Report{
		RunID: "20261226-140000", Total: 1, Passed: 1, PassRate: 1,
		Results: []eval.CaseResult{{ID: "only", Name: "唯一用例", Pass: true, Answer: "ok"}},
	}
	path := filepath.Join(t.TempDir(), "nested", "out", "eval-report.html")
	if err := eval.WriteHTML(path, r); err != nil {
		t.Fatalf("WriteHTML 失败: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取写入的 HTML 失败: %v", err)
	}
	want, err := eval.RenderHTML(r)
	if err != nil {
		t.Fatalf("RenderHTML 失败: %v", err)
	}
	if string(got) != string(want) {
		t.Error("WriteHTML 写出的内容应与 RenderHTML 一致")
	}
	if !strings.HasPrefix(string(got), "<!DOCTYPE html>") {
		t.Error("HTML 文件应以 <!DOCTYPE html> 开头")
	}
	if err := eval.WriteHTML("  ", r); err == nil {
		t.Error("空路径应返回错误")
	}
}
