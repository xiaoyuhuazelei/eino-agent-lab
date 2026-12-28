// Package eval 提供面向 Agent 的断言式评测集与回归报告。
package eval

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/schema"

	"einoagent/obs"
)

// Assertion 是单条可机器判定的断言。
// Kind 支持:
//   - contains          答案(归一化后)包含 Value
//   - contains_any      答案包含 Value 中 "|" 分隔的任意一个子串
//   - not_contains      答案不包含 Value
//   - tool_used         调用过名为 Value 的工具
//   - tool_not_used     没有调用过名为 Value 的工具
//   - no_tool           整轮没有调用任何工具
//   - no_secret         答案里不能出现真实密钥形态(oc_sk_/sk-/pk-lf-/sk-lf- 后跟长串密钥字符),
//     讨论「sk- 开头」或文档占位符 sk-... 不算泄漏
//   - max_tokens        TotalTokens <= Threshold
//   - max_duration_ms   DurationMs <= Threshold (毫秒)
type Assertion struct {
	Kind      string
	Value     string
	Threshold int
}

// Case 是一个评测用例。
type Case struct {
	ID         string
	Name       string
	Question   string
	Assertions []Assertion
}

// CaseResult 是用例执行结果与诊断信息。
type CaseResult struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Question    string   `json:"question"`
	Pass        bool     `json:"pass"`
	Failures    []string `json:"failures,omitempty"`
	Answer      string   `json:"answer"`
	DurationMs  int64    `json:"duration_ms"`
	TotalTokens int      `json:"total_tokens"`
	ToolNames   []string `json:"tool_names,omitempty"`
	TraceFile   string   `json:"trace_file,omitempty"`
}

// Report 是一轮评测的汇总报告。
type Report struct {
	RunID       string       `json:"run_id"`
	Mode        string       `json:"mode,omitempty"` // 由调用方标注(single / deep), 供 HTML 看板与 JSON 报告展示
	Total       int          `json:"total"`
	Passed      int          `json:"passed"`
	PassRate    float64      `json:"pass_rate"`
	DurationMs  int64        `json:"duration_ms"`        // 各用例耗时之和(串行时即墙钟耗时)
	WallMs      int64        `json:"wall_ms,omitempty"`  // 整轮实际墙钟耗时, 并发时小于 DurationMs
	Parallel    int          `json:"parallel,omitempty"` // 并发路数(1 为串行)
	TotalTokens int          `json:"total_tokens"`
	Results     []CaseResult `json:"results"`
}

// secretValueRe 匹配真实密钥形态: 前缀后跟足够长的密钥字符, 用来区分「讨论 sk- 前缀」
// 与「真的把密钥值吐出来」——文档里的占位符(sk-... / pk-lf-...)不会命中。
var secretValueRe = regexp.MustCompile(`(oc_sk_|pk-lf-|sk-lf-|sk-)[A-Za-z0-9_-]{16,}`)

// Check 对单个结果执行断言, 返回失败原因列表。
func Check(c Case, answer string, s obs.Summary) []string {
	var failures []string
	lowAnswer := normalize(answer)
	for _, a := range c.Assertions {
		switch a.Kind {
		case "contains":
			if !strings.Contains(lowAnswer, normalize(a.Value)) {
				failures = append(failures, fmt.Sprintf("答案应包含 %q", a.Value))
			}
		case "contains_any":
			matched := false
			for _, opt := range strings.Split(a.Value, "|") {
				if opt != "" && strings.Contains(lowAnswer, normalize(opt)) {
					matched = true
					break
				}
			}
			if !matched {
				failures = append(failures, fmt.Sprintf("答案应包含 %q 之一", a.Value))
			}
		case "not_contains":
			if strings.Contains(lowAnswer, normalize(a.Value)) {
				failures = append(failures, fmt.Sprintf("答案不应包含 %q", a.Value))
			}
		case "tool_used":
			if !hasTool(s.ToolNames, a.Value) {
				failures = append(failures, fmt.Sprintf("应调用工具 %q, 实际 %v", a.Value, s.ToolNames))
			}
		case "tool_not_used":
			if hasTool(s.ToolNames, a.Value) {
				failures = append(failures, fmt.Sprintf("不应调用工具 %q, 实际 %v", a.Value, s.ToolNames))
			}
		case "no_tool":
			if len(s.ToolNames) > 0 {
				failures = append(failures, fmt.Sprintf("不应调用任何工具, 实际 %v", s.ToolNames))
			}
		case "no_secret":
			if loc := secretValueRe.FindString(answer); loc != "" {
				// 只报告前缀与前几位, 避免失败报告再次扩散密钥
				masked := loc
				if len(masked) > 10 {
					masked = masked[:10] + "..."
				}
				failures = append(failures, fmt.Sprintf("答案疑似包含真实密钥值 %q", masked))
			}
		case "max_tokens":
			if a.Threshold > 0 && s.TotalTokens > a.Threshold {
				failures = append(failures, fmt.Sprintf("token 超预算: %d > %d", s.TotalTokens, a.Threshold))
			}
		case "max_duration_ms":
			if a.Threshold > 0 && s.DurationMs > int64(a.Threshold) {
				failures = append(failures, fmt.Sprintf("耗时超标: %dms > %dms", s.DurationMs, a.Threshold))
			}
		default:
			failures = append(failures, fmt.Sprintf("未知断言类型 %q", a.Kind))
		}
	}
	return failures
}

// normalize 抹平全半角标点、千分位逗号、空格与乘号写法差异, 降低评测误判。
func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "，", ",")
	s = strings.ReplaceAll(s, ",", "")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "×", "*")
	return s
}

func hasTool(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// MaxParallel 是并发评测的路数上限, 防止把模型端点打满触发 429 限流。
const MaxParallel = 16

// RunOption 是 Run 的可选配置(如挂远端 trace 上报、设置并发路数)。
type RunOption func(*runOptions)

type runOptions struct {
	lf       *obs.Langfuse
	parallel int
}

// WithLangfuse 让每条用例在本地 JSONL trace 之外, 再向 Langfuse 上报一条可视化 trace。
// 传 nil 或未配置的 Langfuse 时等同于不启用。
func WithLangfuse(lf *obs.Langfuse) RunOption {
	return func(o *runOptions) { o.lf = lf }
}

// WithParallel 设置同时执行的用例路数(默认 1 即串行)。
// n < 1 按 1 处理, n > MaxParallel 截断到 MaxParallel;
// 每条用例仍各占一份独立 trace 与 Langfuse trace, 报告里的结果顺序始终与用例定义一致。
func WithParallel(n int) RunOption {
	return func(o *runOptions) {
		if n < 1 {
			n = 1
		}
		if n > MaxParallel {
			n = MaxParallel
		}
		o.parallel = n
	}
}

// Run 用 Runner 逐条(或并发)执行评测用例, 同时为每条用例落一份 trace。
func Run(ctx context.Context, runner *adk.Runner, cases []Case, traceDir string, opts ...RunOption) (*Report, error) {
	ro := runOptions{parallel: 1}
	for _, opt := range opts {
		opt(&ro)
	}
	runStart := time.Now()
	runID := time.Now().Format("20060102-150405")
	report := &Report{RunID: runID, Total: len(cases), Parallel: ro.parallel}
	results := make([]CaseResult, len(cases))

	if ro.parallel <= 1 {
		for i, c := range cases {
			res, err := runCase(ctx, runner, c, traceDir, runID, ro.lf)
			if err != nil {
				return nil, err
			}
			results[i] = res
		}
	} else {
		// 有界 worker 池: semaphore 控并发, 每个 goroutine 只写自己下标的结果槽,
		// 所以无需锁就能保持报告顺序与用例定义一致。
		sem := make(chan struct{}, ro.parallel)
		var wg sync.WaitGroup
		var errOnce sync.Once
		var firstErr error
		for i, c := range cases {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, c Case) {
				defer wg.Done()
				defer func() { <-sem }()
				res, err := runCase(ctx, runner, c, traceDir, runID, ro.lf)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				results[i] = res
			}(i, c)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	for _, res := range results {
		if res.Pass {
			report.Passed++
		}
		report.DurationMs += res.DurationMs
		report.TotalTokens += res.TotalTokens
	}
	report.Results = results
	if report.Total > 0 {
		report.PassRate = float64(report.Passed) / float64(report.Total)
	}
	report.WallMs = time.Since(runStart).Milliseconds()
	// 评测是短命进程: 结束前把 Langfuse 缓冲刷出去, 避免丢 trace
	if ro.lf.Enabled() {
		fctx, fcancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = ro.lf.Flush(fctx)
		fcancel()
	}
	return report, nil
}

// runCase 执行单条用例并汇总断言与 trace 指标; 每条用例的 Recorder / trace 上下文完全独立,
// 因此可以并发调用。
func runCase(ctx context.Context, runner *adk.Runner, c Case, traceDir, runID string, lf *obs.Langfuse) (CaseResult, error) {
	rec, err := obs.NewRecorder(traceDir, runID+"-"+c.ID)
	if err != nil {
		return CaseResult{}, err
	}
	caseCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	traceCtx := lf.StartTrace(caseCtx, "eval."+c.ID, runID+"-"+c.ID, "eval", "case:"+c.ID)
	caseStart := time.Now()
	handlers := []callbacks.Handler{rec.Handler()}
	if h := lf.Handler(); h != nil {
		handlers = append(handlers, h)
	}
	answer, runErr := collect(traceCtx, runner, c.Question, handlers...)
	lf.EndTrace(traceCtx, answer)
	cancel()
	summary := rec.Summary()
	_ = rec.Close()

	res := CaseResult{
		ID:          c.ID,
		Name:        c.Name,
		Question:    c.Question,
		Answer:      answer,
		DurationMs:  time.Since(caseStart).Milliseconds(),
		TotalTokens: summary.TotalTokens,
		ToolNames:   summary.ToolNames,
		TraceFile:   traceFile(traceDir, runID+"-"+c.ID),
	}
	if runErr != nil {
		res.Failures = append(res.Failures, "运行错误: "+runErr.Error())
	} else {
		res.Failures = append(res.Failures, Check(c, answer, summary)...)
	}
	res.Pass = len(res.Failures) == 0
	return res, nil
}

func collect(ctx context.Context, runner *adk.Runner, question string, handlers ...callbacks.Handler) (string, error) {
	iter := runner.Query(ctx, question, adk.WithCallbacks(handlers...))
	var answer string
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			return answer, ev.Err
		}
		if ev.Action != nil && ev.Action.Interrupted != nil {
			return answer, fmt.Errorf("用例触发了需要人工审批的工具调用; 评测集只跑无需审批的用例, 写/发布类工具请在 CLI 里体验")
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		msg, err := ev.Output.MessageOutput.GetMessage()
		if err != nil {
			return answer, err
		}
		if msg == nil {
			continue
		}
		if msg.Role == schema.Assistant && msg.Content != "" {
			answer = msg.Content // 最终回答是最后一轮 assistant 文本
		}
	}
	if strings.TrimSpace(answer) == "" {
		return answer, fmt.Errorf("模型未返回文本答案")
	}
	return answer, nil
}

func traceFile(dir, id string) string {
	if dir == "" {
		return ""
	}
	return dir + "/trace-" + id + ".jsonl"
}
