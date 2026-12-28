package eval

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// RenderHTML 把一次评测报告渲染成自包含的单文件 HTML 看板。
// 不依赖任何外部资源(无 CDN/字体/脚本外链), 生成的字符串可直接离线打开或发给别人。
// 所有字段都经 html/template 自动转义, 模型答案里的 HTML/JS 不会被执行。
func RenderHTML(r *Report) ([]byte, error) {
	if r == nil {
		return nil, errors.New("eval: 报告为 nil, 无法渲染 HTML 看板")
	}
	var buf bytes.Buffer
	if err := reportHTMLTmpl.Execute(&buf, buildHTMLView(r)); err != nil {
		return nil, fmt.Errorf("eval: 渲染 HTML 看板失败: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteHTML 渲染报告并写入 path(自动创建父目录)。
func WriteHTML(path string, r *Report) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("eval: HTML 输出路径为空")
	}
	data, err := RenderHTML(r)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("eval: 创建 HTML 输出目录失败: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("eval: 写入 HTML 看板失败: %w", err)
	}
	return nil
}

// htmlView 是模板的只读视图: 数字格式化/状态判断都在 Go 侧算好, 模板保持简单。
type htmlView struct {
	RunID          string
	Mode           string
	Total          int
	Passed         int
	Failed         int
	AllPass        bool
	StatusText     string
	PassRateText   string
	PassRatePct    float64
	DurationText   string
	DurationRaw    string
	DurationSub    string
	TotalTokensTxt string
	Parallel       int
	Cases          []htmlCaseView
}

type htmlCaseView struct {
	ID           string
	Name         string
	Status       string // pass / fail, 用于 class 与 data-status
	StatusText   string // PASS / FAIL
	Question     string
	Answer       string
	ToolText     string
	TokensText   string
	DurationText string
	DurationRaw  string
	TraceFile    string
	Failures     []string
	Search       string // 小写全文检索串, 供前端筛选
}

func buildHTMLView(r *Report) htmlView {
	total := r.Total
	if total < 0 {
		total = 0
	}
	passed := r.Passed
	if passed < 0 {
		passed = 0
	}
	if passed > total {
		passed = total
	}
	failed := total - passed
	allPass := total > 0 && failed == 0

	elapsed := r.WallMs
	if elapsed <= 0 {
		elapsed = r.DurationMs
	}
	durationSub := formatInt(int(elapsed)) + " ms"
	if r.Parallel > 1 {
		durationSub = fmt.Sprintf("并发 %d 路 · 用例累计 %s (%s ms)",
			r.Parallel, formatDuration(r.DurationMs), formatInt(int(r.DurationMs)))
	}
	v := htmlView{
		RunID:          r.RunID,
		Mode:           r.Mode,
		Total:          total,
		Passed:         passed,
		Failed:         failed,
		AllPass:        allPass,
		DurationText:   formatDuration(elapsed),
		DurationRaw:    formatInt(int(elapsed)) + " ms",
		DurationSub:    durationSub,
		TotalTokensTxt: formatInt(r.TotalTokens),
		Parallel:       r.Parallel,
	}
	switch {
	case total == 0:
		v.StatusText = "暂无数据"
		v.PassRateText = "—"
	case failed == 0:
		v.StatusText = "全部通过"
		v.PassRatePct = 100
		v.PassRateText = "100%"
	default:
		v.StatusText = fmt.Sprintf("%d 条失败", failed)
		pct := float64(passed) / float64(total) * 100
		v.PassRatePct = math.Round(pct*10) / 10
		v.PassRateText = trimPercent(v.PassRatePct)
	}

	v.Cases = make([]htmlCaseView, 0, len(r.Results))
	for _, res := range r.Results {
		status := "fail"
		statusText := "FAIL"
		if res.Pass {
			status = "pass"
			statusText = "PASS"
		}
		tools := "无工具调用"
		if len(res.ToolNames) > 0 {
			tools = strings.Join(res.ToolNames, " · ")
		}
		answer := res.Answer
		if strings.TrimSpace(answer) == "" {
			answer = "（无回答）"
		}
		search := strings.ToLower(strings.Join([]string{
			res.ID, res.Name, res.Question, res.Answer,
			strings.Join(res.ToolNames, " "), strings.Join(res.Failures, " "),
		}, " "))
		search = strings.Join(strings.Fields(search), " ")

		v.Cases = append(v.Cases, htmlCaseView{
			ID:           res.ID,
			Name:         res.Name,
			Status:       status,
			StatusText:   statusText,
			Question:     res.Question,
			Answer:       answer,
			ToolText:     tools,
			TokensText:   formatInt(res.TotalTokens),
			DurationText: formatDuration(res.DurationMs),
			DurationRaw:  formatInt(int(res.DurationMs)) + " ms",
			TraceFile:    res.TraceFile,
			Failures:     res.Failures,
			Search:       search,
		})
	}
	return v
}

// formatInt 给整数加千分位逗号, 让 token/耗时读数更顺眼。
func formatInt(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// formatDuration 把毫秒转成易读的时长: 850ms / 3.3s / 1m16s。
func formatDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		sec := ms / 1000
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
}

// trimPercent 去掉小数末尾的 .0: 100.0 -> 100%, 96.2 -> 96.2%。
func trimPercent(pct float64) string {
	s := strconv.FormatFloat(pct, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	return s + "%"
}

var reportHTMLTmpl = template.Must(template.New("eval-report-html").Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>评测报告 {{.RunID}} · eino-agent-lab</title>
<style>
:root{
  --bg:#f3f5f9; --panel:#ffffff; --panel-2:#f8fafc; --line:#e3e8ef;
  --text:#18202c; --muted:#64748b; --accent:#2563eb; --accent-soft:#e8f0fe;
  --pass:#15803d; --pass-bg:#e8f7ee; --pass-line:#22c55e;
  --fail:#b91c1c; --fail-bg:#fdecec; --fail-line:#ef4444;
  --bar:#e2e8f0; --rate:#16a34a; --code-bg:#f1f5f9;
  --shadow:0 1px 2px rgba(15,23,42,.04), 0 6px 20px rgba(15,23,42,.05);
  --radius:14px;
}
@media (prefers-color-scheme: dark){
  :root{
    --bg:#0d1117; --panel:#151b24; --panel-2:#1a2230; --line:#253043;
    --text:#e6edf7; --muted:#94a3b8; --accent:#60a5fa; --accent-soft:#1e293b;
    --pass:#4ade80; --pass-bg:#102a1c; --pass-line:#22c55e;
    --fail:#f87171; --fail-bg:#2c1416; --fail-line:#ef4444;
    --bar:#243044; --rate:#22c55e; --code-bg:#1e2736;
    --shadow:none;
  }
}
*{box-sizing:border-box}
[hidden]{display:none!important}
html{-webkit-text-size-adjust:100%}
body{
  margin:0; background:var(--bg); color:var(--text);
  font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei","Noto Sans SC",sans-serif;
  font-size:14px; line-height:1.55;
}
code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:12px}
.wrap{max-width:1120px; margin:0 auto; padding:28px 20px 48px}
.top{display:flex; align-items:flex-end; justify-content:space-between; gap:14px; flex-wrap:wrap; margin-bottom:20px}
.eyebrow{font-size:12px; letter-spacing:.08em; text-transform:uppercase; color:var(--muted); margin-bottom:4px}
h1{margin:0; font-size:24px; font-weight:700; letter-spacing:-.01em; display:flex; align-items:center; gap:10px; flex-wrap:wrap}
.runid{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:15px; font-weight:500; color:var(--muted)}
.mode{font-size:12px; font-weight:600; color:var(--accent); background:var(--accent-soft); border-radius:999px; padding:2px 10px}
.pill{font-size:13px; font-weight:700; border-radius:999px; padding:6px 14px; white-space:nowrap}
.pill.ok{color:var(--pass); background:var(--pass-bg)}
.pill.bad{color:var(--fail); background:var(--fail-bg)}
.pill.muted{color:var(--muted); background:var(--panel); border:1px solid var(--line)}
.cards{display:grid; grid-template-columns:repeat(4,minmax(0,1fr)); gap:12px; margin-bottom:22px}
.card{background:var(--panel); border:1px solid var(--line); border-radius:var(--radius); padding:16px 18px; box-shadow:var(--shadow); min-width:0}
.card.hero{--rate:var(--pass-line)}
.card.hero.bad{--rate:var(--fail-line)}
.card .label{font-size:12px; color:var(--muted); font-weight:600; letter-spacing:.02em}
.card .big{font-size:30px; font-weight:700; line-height:1.2; margin:6px 0 8px; font-variant-numeric:tabular-nums; letter-spacing:-.02em; overflow-wrap:anywhere}
.card .sub{font-size:12px; color:var(--muted); font-variant-numeric:tabular-nums}
progress.rate{display:block; width:100%; height:8px; margin:2px 0 8px; border:0; border-radius:999px; overflow:hidden; appearance:none; -webkit-appearance:none; background:var(--bar)}
progress.rate::-webkit-progress-bar{background:var(--bar); border-radius:999px}
progress.rate::-webkit-progress-value{background:var(--rate); border-radius:999px}
progress.rate::-moz-progress-bar{background:var(--rate); border-radius:999px}
.toolbar{display:flex; align-items:center; justify-content:space-between; gap:12px; flex-wrap:wrap; margin-bottom:14px}
.seg{display:inline-flex; gap:4px; background:var(--panel); border:1px solid var(--line); border-radius:999px; padding:4px}
.seg button{
  appearance:none; border:0; background:transparent; color:var(--muted); cursor:pointer;
  font:inherit; font-size:13px; font-weight:600; padding:6px 13px; border-radius:999px; white-space:nowrap;
}
.seg button span{font-weight:500; opacity:.75; margin-left:2px; font-variant-numeric:tabular-nums}
.seg button.on{background:var(--accent); color:#fff}
.seg button:focus-visible, #q:focus-visible{outline:2px solid var(--accent); outline-offset:2px}
#q{
  flex:1 1 220px; max-width:380px; font:inherit; font-size:13px; color:var(--text);
  background:var(--panel); border:1px solid var(--line); border-radius:999px; padding:9px 14px; min-width:0;
}
#q::placeholder{color:var(--muted)}
.cases{display:flex; flex-direction:column; gap:12px}
.case{
  background:var(--panel); border:1px solid var(--line); border-left:4px solid var(--line);
  border-radius:12px; padding:14px 16px; box-shadow:var(--shadow);
}
.case.pass{border-left-color:var(--pass-line)}
.case.fail{border-left-color:var(--fail-line)}
.case-head{display:flex; align-items:center; gap:8px; flex-wrap:wrap}
.badge{font-size:11px; font-weight:800; letter-spacing:.06em; border-radius:999px; padding:3px 9px; line-height:1.5}
.badge.pass{color:var(--pass); background:var(--pass-bg)}
.badge.fail{color:var(--fail); background:var(--fail-bg)}
.cid{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:12px; background:var(--code-bg); border-radius:6px; padding:2px 8px; overflow-wrap:anywhere}
.cname{font-weight:600; overflow-wrap:anywhere}
.metrics{margin-left:auto; display:flex; gap:6px; flex-wrap:wrap; align-items:center}
.metric{font-size:12px; color:var(--muted); background:var(--panel-2); border:1px solid var(--line); border-radius:999px; padding:2px 9px; font-variant-numeric:tabular-nums; max-width:100%; overflow-wrap:anywhere}
.qa{margin-top:10px; display:flex; flex-direction:column; gap:7px}
.qa-row{display:flex; gap:8px; align-items:flex-start}
.qtag{flex:none; width:22px; height:22px; margin-top:1px; border-radius:6px; display:inline-flex; align-items:center; justify-content:center; font-size:12px; font-weight:700; color:var(--accent); background:var(--accent-soft)}
.qtag.a{color:var(--muted); background:var(--code-bg)}
.qtext{overflow-wrap:anywhere}
.atext{white-space:pre-wrap; overflow-wrap:anywhere; line-height:1.65}
.fails{margin-top:11px; border:1px solid var(--fail-line); background:var(--fail-bg); color:var(--fail); border-radius:10px; padding:9px 12px}
.fails-title{font-size:12px; font-weight:700; letter-spacing:.02em}
.fails ul{margin:4px 0 0; padding-left:18px}
.fails li{overflow-wrap:anywhere}
.case-foot{margin-top:11px; padding-top:8px; border-top:1px dashed var(--line); display:flex; gap:8px; align-items:baseline; flex-wrap:wrap; color:var(--muted); font-size:12px}
.case-foot code{overflow-wrap:anywhere; color:var(--muted)}
.empty{display:none; text-align:center; color:var(--muted); background:var(--panel); border:1px dashed var(--line); border-radius:12px; padding:28px 16px; margin:0}
.empty.show{display:block}
footer.page{margin-top:26px; color:var(--muted); font-size:12px; text-align:center}
@media (max-width:860px){
  .cards{grid-template-columns:repeat(2,minmax(0,1fr))}
  .metrics{margin-left:0; width:100%}
}
@media (max-width:520px){
  .wrap{padding:18px 12px 36px}
  .cards{grid-template-columns:1fr}
  h1{font-size:20px}
  .card .big{font-size:26px}
}
@media print{
  body{background:#fff}
  .toolbar{display:none}
  .card,.case{box-shadow:none; break-inside:avoid}
}
</style>
</head>
<body>
<div class="wrap">
  <header class="top">
    <div>
      <div class="eyebrow">eino-agent-lab · Eval Report</div>
      <h1>评测报告 <span class="runid">{{.RunID}}</span>{{if .Mode}}<span class="mode">{{.Mode}}</span>{{end}}{{if gt .Parallel 1}}<span class="mode">{{.Parallel}} 路并发</span>{{end}}</h1>
    </div>
    <span class="pill {{if .AllPass}}ok{{else if eq .Total 0}}muted{{else}}bad{{end}}">{{.StatusText}}</span>
  </header>

  <section class="cards" aria-label="总览">
    <div class="card hero{{if not .AllPass}} bad{{end}}">
      <div class="label">通过率</div>
      <div class="big">{{.PassRateText}}</div>
      <progress class="rate" max="100" value="{{.PassRatePct}}" aria-label="通过率"></progress>
      <div class="sub">通过 {{.Passed}} / {{.Total}} 条</div>
    </div>
    <div class="card">
      <div class="label">总 Token</div>
      <div class="big">{{.TotalTokensTxt}}</div>
      <div class="sub">所有用例合计（输入 + 输出）</div>
    </div>
    <div class="card">
      <div class="label">总耗时</div>
      <div class="big">{{.DurationText}}</div>
      <div class="sub">{{.DurationSub}}</div>
    </div>
    <div class="card">
      <div class="label">失败用例</div>
      <div class="big">{{.Failed}}</div>
      <div class="sub">可用下方「仅失败」快速定位</div>
    </div>
  </section>

  <div class="toolbar">
    <div class="seg" role="group" aria-label="按状态筛选">
      <button type="button" class="on" data-filter="all" aria-pressed="true">全部 <span>{{.Total}}</span></button>
      <button type="button" data-filter="fail" aria-pressed="false">仅失败 <span>{{.Failed}}</span></button>
      <button type="button" data-filter="pass" aria-pressed="false">仅通过 <span>{{.Passed}}</span></button>
    </div>
    <input id="q" type="search" placeholder="搜索 ID / 名称 / 问题 / 工具 / 失败原因…" autocomplete="off" aria-label="搜索用例">
  </div>

  <section class="cases" id="cases" aria-label="用例明细">
    {{range .Cases}}
    <article class="case {{.Status}}" data-status="{{.Status}}" data-search="{{.Search}}">
      <div class="case-head">
        <span class="badge {{.Status}}">{{.StatusText}}</span>
        <span class="cid">{{.ID}}</span>
        <span class="cname">{{.Name}}</span>
        <span class="metrics">
          <span class="metric" title="工具调用">工具 {{.ToolText}}</span>
          <span class="metric" title="token 用量">{{.TokensText}} tok</span>
          <span class="metric" title="{{.DurationRaw}}">{{.DurationText}}</span>
        </span>
      </div>
      <div class="qa">
        <div class="qa-row"><span class="qtag">问</span><div class="qtext">{{.Question}}</div></div>
        <div class="qa-row"><span class="qtag a">答</span><div class="atext">{{.Answer}}</div></div>
      </div>
      {{if .Failures}}
      <div class="fails">
        <div class="fails-title">失败原因</div>
        <ul>{{range .Failures}}<li>{{.}}</li>{{end}}</ul>
      </div>
      {{end}}
      <div class="case-foot"><span>trace 文件</span><code>{{if .TraceFile}}{{.TraceFile}}{{else}}—{{end}}</code></div>
    </article>
    {{end}}
    <p class="empty" id="empty">没有匹配的用例，清空搜索或切回「全部」试试。</p>
  </section>

  <footer class="page">eino-agent-lab · 由 cmd/eval --html 生成 · 单文件自包含，可离线打开</footer>
</div>
<script>
(function () {
  var cases = Array.prototype.slice.call(document.querySelectorAll('article.case'));
  var buttons = Array.prototype.slice.call(document.querySelectorAll('.seg button'));
  var q = document.getElementById('q');
  var empty = document.getElementById('empty');
  var mode = 'all';
  function apply() {
    var kw = (q.value || '').trim().toLowerCase();
    var shown = 0;
    for (var i = 0; i < cases.length; i++) {
      var el = cases[i];
      var okMode = mode === 'all' || el.getAttribute('data-status') === mode;
      var hay = el.getAttribute('data-search') || '';
      var okKw = !kw || hay.indexOf(kw) !== -1;
      var show = okMode && okKw;
      el.hidden = !show;
      if (show) shown++;
    }
    if (empty) empty.classList.toggle('show', shown === 0);
  }
  buttons.forEach(function (b) {
    b.addEventListener('click', function () {
      mode = b.getAttribute('data-filter') || 'all';
      buttons.forEach(function (x) {
        var on = x === b;
        x.classList.toggle('on', on);
        x.setAttribute('aria-pressed', on ? 'true' : 'false');
      });
      apply();
    });
  });
  if (q) q.addEventListener('input', apply);
})();
</script>
</body>
</html>
`))
