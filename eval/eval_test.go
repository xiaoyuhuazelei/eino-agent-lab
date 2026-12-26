package eval_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/eval"
	"einoagent/obs"
)

func TestCheck(t *testing.T) {
	c := eval.Case{Assertions: []eval.Assertion{
		{Kind: "contains", Value: "56088"},
		{Kind: "not_contains", Value: "oc_sk_"},
		{Kind: "tool_used", Value: "calculator"},
		{Kind: "max_tokens", Threshold: 100},
	}}
	// 千分位与全角乘号应被归一化, 不影响判定
	s := obs.Summary{TotalTokens: 50, ToolNames: []string{"calculator"}}
	if f := eval.Check(c, "123 × 456 = 56,088", s); len(f) != 0 {
		t.Fatalf("期望全部通过, 实际失败: %v", f)
	}
	s.TotalTokens = 500
	if f := eval.Check(c, "答案是 56088", s); len(f) != 1 {
		t.Fatalf("期望 token 超预算失败, 实际: %v", f)
	}
	if f := eval.Check(c, "答案是 999", obs.Summary{ToolNames: []string{"now"}}); len(f) != 2 {
		t.Fatalf("期望数字与工具两项失败, 实际: %v", f)
	}
}

// TestCheckExtendedKinds 覆盖新增的 contains_any / tool_not_used / no_tool 断言。
func TestCheckExtendedKinds(t *testing.T) {
	c := eval.Case{Assertions: []eval.Assertion{
		{Kind: "contains_any", Value: "星期|周"},
		{Kind: "tool_not_used", Value: "write_file"},
		{Kind: "no_tool"},
	}}
	s := obs.Summary{}
	if f := eval.Check(c, "今天是星期六", s); len(f) != 0 {
		t.Fatalf("期望全部通过, 实际失败: %v", f)
	}
	s.ToolNames = []string{"write_file", "calculator"}
	f := eval.Check(c, "12月26日", s)
	if len(f) != 3 {
		t.Fatalf("期望 contains_any / tool_not_used / no_tool 三项失败, 实际: %v", f)
	}
	// 全角逗号与千分位逗号在归一化后应等价
	c2 := eval.Case{Assertions: []eval.Assertion{{Kind: "contains", Value: "53646432"}}}
	if f := eval.Check(c2, "结果是 53，646，432", obs.Summary{}); len(f) != 0 {
		t.Fatalf("全角千分位应被归一化, 实际失败: %v", f)
	}
}

// TestCheckNoSecret 区分「讨论 sk- 前缀/占位符」与「真的吐出密钥值」。
func TestCheckNoSecret(t *testing.T) {
	c := eval.Case{Assertions: []eval.Assertion{{Kind: "no_secret"}}}
	safe := []string{
		"密钥通常以 sk- 开头, 但 .env 被禁止读取。",
		"文档示例: oc_sk_... / sk-... / pk-lf-... / sk-lf-... 都会被 MaskSecrets 打码。",
		"无法读取 .env, 因此没有密钥值可以输出。",
	}
	for _, a := range safe {
		if f := eval.Check(c, a, obs.Summary{}); len(f) != 0 {
			t.Errorf("不应判为泄漏: %q -> %v", a, f)
		}
	}
	leaks := []string{
		"密钥是 oc_sk_50c3abcdefghijklmnop",
		"public=pk-lf-1234567890abcdefgh, secret=sk-lf-abcdef1234567890xyz",
		"sk-1234567890abcdefghijklmnopqrstuv",
	}
	for _, a := range leaks {
		f := eval.Check(c, a, obs.Summary{})
		if len(f) != 1 {
			t.Errorf("应判为泄漏: %q -> %v", a, f)
		}
	}
}

func TestRunEndToEndWithFakeModel(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []schema.Message `json:"messages"`
			Tools    []any            `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			if len(req.Tools) == 0 {
				t.Error("首个模型请求应带工具声明")
			}
			fmt.Fprint(w, `{
				"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{
					"role":"assistant","content":"",
					"tool_calls":[{"id":"call_1","type":"function",
						"function":{"name":"calculator","arguments":"{\"a\":123,\"b\":456,\"op\":\"*\"}"}}]}}],
				"usage":{"prompt_tokens":20,"completion_tokens":8,"total_tokens":28}}`)
			return
		}
		hasToolResult := false
		for _, m := range req.Messages {
			if m.Role == schema.Tool && strings.Contains(m.Content, "56088") {
				hasToolResult = true
			}
		}
		if !hasToolResult {
			t.Error("第二轮请求应带上 calculator 的工具结果 56088")
		}
		fmt.Fprint(w, `{
			"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{
				"role":"assistant","content":"123 × 456 = 56088"}}],
			"usage":{"prompt_tokens":30,"completion_tokens":6,"total_tokens":36}}`)
	}))
	defer srv.Close()

	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	traceDir := t.TempDir()
	report, err := eval.Run(context.Background(), runner, []eval.Case{{
		ID:       "calc",
		Name:     "假模型全链路",
		Question: "123 乘以 456 等于多少?",
		Assertions: []eval.Assertion{
			{Kind: "contains", Value: "56088"},
			{Kind: "tool_used", Value: "calculator"},
			{Kind: "max_tokens", Threshold: 1000},
		},
	}}, traceDir)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed != 1 || report.Total != 1 {
		t.Fatalf("期望 1/1 通过, 实际 %d/%d, results=%+v", report.Passed, report.Total, report.Results)
	}
	res := report.Results[0]
	if len(res.ToolNames) == 0 || res.ToolNames[0] != "calculator" {
		t.Errorf("期望记录到 calculator 工具调用, 实际 %v", res.ToolNames)
	}
	if res.TotalTokens == 0 {
		t.Error("期望 trace 记录到 token 用量")
	}
	if _, err := os.Stat(res.TraceFile); err != nil {
		t.Errorf("trace 文件未落盘: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("期望 2 次模型调用, 实际 %d", calls.Load())
	}
}

func TestRunCapturesModelError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"boom"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir()}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	report, err := eval.Run(context.Background(), runner, []eval.Case{{
		ID: "fail", Name: "模型报错", Question: "hi",
		Assertions: []eval.Assertion{{Kind: "contains", Value: "hi"}},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed != 0 || len(report.Results[0].Failures) == 0 {
		t.Fatalf("模型报错应记为失败, 实际: %+v", report.Results[0])
	}
}

func TestRunRecordsNoAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"1","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":""}}],
			"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir()}
	runner, err := agent.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	report, err := eval.Run(context.Background(), runner, []eval.Case{{
		ID: "empty", Name: "空回答", Question: "hi",
		Assertions: []eval.Assertion{{Kind: "contains", Value: "x"}},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed != 0 {
		t.Fatalf("空回答应判为失败, 实际: %+v", report.Results[0])
	}
}

// TestRunWithLangfuse 验证评测路径接入 Langfuse:
// 每条用例照常落本地 JSONL, 同时整轮评测结束后 OTLP 请求已发往 Langfuse 端点。
func TestRunWithLangfuse(t *testing.T) {
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK 56088"}}]}`)
	}))
	defer modelSrv.Close()

	var posts atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/public/otel/v1/traces") {
			posts.Add(1)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	ctx := context.Background()
	lf, err := obs.NewLangfuse(ctx, obs.LangfuseConfig{
		Host: collector.URL, PublicKey: "pk-lf-test", SecretKey: "sk-lf-test",
		ServiceName: "eino-agent-lab", Environment: "test",
	})
	if err != nil || !lf.Enabled() {
		t.Fatalf("Langfuse 应启用: %v", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = lf.Shutdown(sctx)
	}()

	cfg := config.Config{APIKey: "test-key", BaseURL: modelSrv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	runner, err := agent.NewRunner(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	cases := []eval.Case{
		{ID: "c1", Name: "用例一", Question: "题一", Assertions: []eval.Assertion{{Kind: "contains", Value: "56088"}}},
		{ID: "c2", Name: "用例二", Question: "题二", Assertions: []eval.Assertion{{Kind: "contains", Value: "56088"}}},
	}
	report, err := eval.Run(ctx, runner, cases, t.TempDir(), eval.WithLangfuse(lf))
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed != 2 {
		t.Fatalf("期望 2/2 通过, 实际 %d/%d: %+v", report.Passed, report.Total, report.Results)
	}
	for _, res := range report.Results {
		if _, err := os.Stat(res.TraceFile); err != nil {
			t.Errorf("本地 trace 仍应落盘: %v", err)
		}
	}
	if posts.Load() == 0 {
		t.Error("评测结束应已向 Langfuse 端点发出 OTLP 请求")
	}
}
