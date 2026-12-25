package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
)

// TestDeepRunnerDelegation 用假服务器验证 DeepAgent 的委派链路(不消耗真实额度):
// 规划者先发 task 委派给 analyst, analyst 调 calculator 拿结果回报, 规划者再总结。
func TestDeepRunnerDelegation(t *testing.T) {
	leadToolNames := map[string]bool{}
	var sawSubagent bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []schema.Message `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		sys, hasToolResult := "", ""
		for _, m := range req.Messages {
			switch m.Role {
			case schema.System:
				sys = m.Content
			case schema.Tool:
				hasToolResult = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(sys, "任务规划者"):
			for _, tl := range req.Tools {
				leadToolNames[tl.Function.Name] = true
			}
			if hasToolResult == "" {
				fmt.Fprint(w, `{
					"id":"1","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"tool_calls","message":{
						"role":"assistant","content":"",
						"tool_calls":[{"id":"call_task","type":"function","function":{
							"name":"task","arguments":"{\"subagent_type\":\"analyst\",\"description\":\"计算 123*456\"}"}}]}}],
					"usage":{"prompt_tokens":50,"completion_tokens":10,"total_tokens":60}}`)
				return
			}
			fmt.Fprint(w, `{
				"id":"2","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{
					"role":"assistant","content":"委派 analyst 算得: 123 × 456 = 56088"}}],
				"usage":{"prompt_tokens":60,"completion_tokens":10,"total_tokens":70}}`)
		case strings.Contains(sys, "计算与时间专员"):
			sawSubagent = true
			if hasToolResult == "" {
				fmt.Fprint(w, `{
					"id":"3","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"tool_calls","message":{
						"role":"assistant","content":"",
						"tool_calls":[{"id":"call_calc","type":"function","function":{
							"name":"calculator","arguments":"{\"a\":123,\"b\":456,\"op\":\"*\"}"}}]}}],
					"usage":{"prompt_tokens":30,"completion_tokens":8,"total_tokens":38}}`)
				return
			}
			fmt.Fprint(w, `{
				"id":"4","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{
					"role":"assistant","content":"56088"}}],
				"usage":{"prompt_tokens":35,"completion_tokens":4,"total_tokens":39}}`)
		default:
			t.Errorf("出现未预期的模型调用, system=%q", sys)
			http.Error(w, "unexpected agent", 500)
		}
	}))
	defer srv.Close()

	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	runner, err := agent.NewDeepRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	iter := runner.Query(context.Background(), "123 乘以 456 等于多少?")
	answer := ""
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("运行出错: %v", ev.Err)
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		msg, err := ev.Output.MessageOutput.GetMessage()
		if err != nil || msg == nil {
			continue
		}
		if msg.Role == schema.Assistant && msg.Content != "" {
			answer = msg.Content
		}
	}

	if !strings.Contains(answer, "56088") {
		t.Fatalf("最终回答应包含 56088, 实际 %q", answer)
	}
	if !sawSubagent {
		t.Error("没有调用到 analyst 子 Agent")
	}
	if !leadToolNames["task"] {
		t.Errorf("规划者应声明 task 工具, 实际 %v", leadToolNames)
	}
	if !leadToolNames["write_todos"] {
		t.Errorf("规划者应声明内置 write_todos 工具, 实际 %v", leadToolNames)
	}
	if leadToolNames["calculator"] {
		t.Error("calculator 不应出现在规划者的工具列表里, 它应由 analyst 持有")
	}
}
