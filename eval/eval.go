// Package eval 提供面向 Agent 的断言式评测集与回归报告。
package eval

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/schema"

	"einoagent/obs"
)

// Assertion 是单条可机器判定的断言。
type Assertion struct {
	Kind      string // contains / not_contains / tool_used / max_tokens / max_duration_ms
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
	Total       int          `json:"total"`
	Passed      int          `json:"passed"`
	PassRate    float64      `json:"pass_rate"`
	DurationMs  int64        `json:"duration_ms"`
	TotalTokens int          `json:"total_tokens"`
	Results     []CaseResult `json:"results"`
}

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
		case "not_contains":
			if strings.Contains(lowAnswer, normalize(a.Value)) {
				failures = append(failures, fmt.Sprintf("答案不应包含 %q", a.Value))
			}
		case "tool_used":
			if !hasTool(s.ToolNames, a.Value) {
				failures = append(failures, fmt.Sprintf("应调用工具 %q, 实际 %v", a.Value, s.ToolNames))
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

// normalize 抹平数字千分位逗号、空格与乘号写法差异, 降低评测误判。
func normalize(s string) string {
	s = strings.ToLower(s)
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

// RunOption 是 Run 的可选配置(如挂远端 trace 上报)。
type RunOption func(*runOptions)

type runOptions struct {
	lf *obs.Langfuse
}

// WithLangfuse 让每条用例在本地 JSONL trace 之外, 再向 Langfuse 上报一条可视化 trace。
// 传 nil 或未配置的 Langfuse 时等同于不启用。
func WithLangfuse(lf *obs.Langfuse) RunOption {
	return func(o *runOptions) { o.lf = lf }
}

// Run 用 Runner 逐条执行评测用例, 同时为每条用例落一份 trace。
func Run(ctx context.Context, runner *adk.Runner, cases []Case, traceDir string, opts ...RunOption) (*Report, error) {
	var ro runOptions
	for _, opt := range opts {
		opt(&ro)
	}
	runID := time.Now().Format("20060102-150405")
	report := &Report{RunID: runID, Total: len(cases)}

	for _, c := range cases {
		rec, err := obs.NewRecorder(traceDir, runID+"-"+c.ID)
		if err != nil {
			return nil, err
		}
		caseCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		traceCtx := ro.lf.StartTrace(caseCtx, "eval."+c.ID, runID+"-"+c.ID, "eval", "case:"+c.ID)
		caseStart := time.Now()
		handlers := []callbacks.Handler{rec.Handler()}
		if h := ro.lf.Handler(); h != nil {
			handlers = append(handlers, h)
		}
		answer, runErr := collect(traceCtx, runner, c.Question, handlers...)
		ro.lf.EndTrace(traceCtx, answer)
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
		if res.Pass {
			report.Passed++
		}
		report.DurationMs += res.DurationMs
		report.TotalTokens += res.TotalTokens
		report.Results = append(report.Results, res)
	}
	if report.Total > 0 {
		report.PassRate = float64(report.Passed) / float64(report.Total)
	}
	// 评测是短命进程: 结束前把 Langfuse 缓冲刷出去, 避免丢 trace
	if ro.lf.Enabled() {
		fctx, fcancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = ro.lf.Flush(fctx)
		fcancel()
	}
	return report, nil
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
