package eval_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/eval"
)

// TestRunParallelOverlapAndOrder 用假模型验证三点:
// 1) 多个用例确实同时打到模型(不是假并发);
// 2) 故意让靠前的用例更晚完成, 报告结果顺序仍与 cases 定义一致;
// 3) 并发下每条用例的本地 JSONL trace 与 token 统计都独立完整。
func TestRunParallelOverlapAndOrder(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []schema.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		question := req.Messages[len(req.Messages)-1].Content
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		// 等到 3 个请求都进入 handler 才放行; 若实现是串行, 最多各等 2s 后超时返回。
		deadline := time.Now().Add(2 * time.Second)
		for inFlight.Load() < 3 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		// 故意让第一个用例最后完成, 检验结果槽按下标写回、顺序不乱。
		switch question {
		case "问题A":
			time.Sleep(120 * time.Millisecond)
		case "问题B":
			time.Sleep(60 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{
			"id":"1","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"答案:%s"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, question)
	}))
	defer srv.Close()

	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cases := []eval.Case{
		{ID: "c-a", Name: "用例A", Question: "问题A", Assertions: []eval.Assertion{{Kind: "contains", Value: "答案:问题A"}}},
		{ID: "c-b", Name: "用例B", Question: "问题B", Assertions: []eval.Assertion{{Kind: "contains", Value: "答案:问题B"}}},
		{ID: "c-c", Name: "用例C", Question: "问题C", Assertions: []eval.Assertion{{Kind: "contains", Value: "答案:问题C"}}},
	}
	traceDir := t.TempDir()
	report, err := eval.Run(context.Background(), runner, cases, traceDir, eval.WithParallel(3))
	if err != nil {
		t.Fatal(err)
	}
	if got := maxInFlight.Load(); got < 3 {
		t.Errorf("期望 3 路同时进入模型, 实际最大并发 %d", got)
	}
	if report.Parallel != 3 || report.Total != 3 || report.Passed != 3 {
		t.Fatalf("并发报告汇总不对: parallel=%d total=%d passed=%d", report.Parallel, report.Total, report.Passed)
	}
	if report.WallMs <= 0 || report.DurationMs <= 0 {
		t.Errorf("应记录墙钟耗时与用例累计耗时: wall=%d duration=%d", report.WallMs, report.DurationMs)
	}
	if report.TotalTokens != 45 {
		t.Errorf("期望 3 条用例合计 45 tokens, 实际 %d", report.TotalTokens)
	}
	for i, want := range cases {
		got := report.Results[i]
		if got.ID != want.ID || got.Answer != "答案:"+want.Question || !got.Pass {
			t.Errorf("第 %d 条结果顺序/内容不对: %+v", i, got)
		}
		if _, err := os.Stat(got.TraceFile); err != nil {
			t.Errorf("第 %d 条用例未落独立 trace: %v", i, err)
		}
	}
}

// TestRunParallelNormalizesLimit 验证 WithParallel 会把 0/负数归一为 1、超过上限截断到 MaxParallel。
func TestRunParallelNormalizesLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}],
			"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer srv.Close()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cases := []eval.Case{{ID: "single", Name: "单条", Question: "hi", Assertions: []eval.Assertion{{Kind: "contains", Value: "OK"}}}}
	for _, tc := range []struct {
		in   int
		want int
	}{
		{in: 0, want: 1},
		{in: -3, want: 1},
		{in: eval.MaxParallel + 100, want: eval.MaxParallel},
	} {
		report, err := eval.Run(context.Background(), runner, cases, t.TempDir(), eval.WithParallel(tc.in))
		if err != nil {
			t.Fatalf("WithParallel(%d) 报错: %v", tc.in, err)
		}
		if report.Parallel != tc.want || report.Passed != 1 {
			t.Errorf("WithParallel(%d): parallel=%d passed=%d, 期望 parallel=%d passed=1",
				tc.in, report.Parallel, report.Passed, tc.want)
		}
	}
}
