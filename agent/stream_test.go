package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
)

// writeSSE 按 OpenAI 流式协议输出: 先 role 帧, 再内容增量/ToolCall 帧, 最后 finish + usage 和 [DONE]。
func writeSSE(w http.ResponseWriter, chunks []string, calls []fakeToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	send := func(v any) {
		raw, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	base := func() map[string]any {
		return map[string]any{
			"id": "chatcmpl-fake", "object": "chat.completion.chunk",
			"created": 1, "model": "fake",
		}
	}
	// 首帧给出 role
	first := base()
	first["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}}
	send(first)

	for _, c := range chunks {
		frame := base()
		frame["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{"content": c}, "finish_reason": nil}}
		send(frame)
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
		var tcs []any
		for i, c := range calls {
			raw, _ := json.Marshal(c.Args)
			tcs = append(tcs, map[string]any{
				"index": i, "id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": string(raw)},
			})
		}
		frame := base()
		frame["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": tcs}, "finish_reason": nil}}
		send(frame)
	}
	last := base()
	last["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}
	last["usage"] = map[string]any{"prompt_tokens": 20, "completion_tokens": 8, "total_tokens": 28}
	send(last)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// streamingFakeModel 第一次请求返回 write_file 工具调用(流式), 之后按工具结果流式输出中文回答。
type streamingFakeModel struct {
	mu        sync.Mutex
	calls     int
	streams   int // 收到 stream=true 的请求数
	toolNames []string
	toolSeen  []string
}

func (m *streamingFakeModel) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool             `json:"stream"`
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
		m.mu.Lock()
		m.calls++
		n := m.calls
		if req.Stream {
			m.streams++
		}
		if n == 1 {
			for _, tl := range req.Tools {
				m.toolNames = append(m.toolNames, tl.Function.Name)
			}
		}
		var toolMsgs []string
		for _, msg := range req.Messages {
			if msg.Role == schema.Tool {
				toolMsgs = append(toolMsgs, msg.Content)
			}
		}
		if n > 1 {
			m.toolSeen = append([]string(nil), toolMsgs...)
		}
		m.mu.Unlock()

		if !req.Stream {
			writeChatJSON(w, "非流式回答", nil)
			return
		}
		if n == 1 {
			writeSSE(w, nil, []fakeToolCall{{
				ID: "call_write", Name: "write_file",
				Args: map[string]any{"path": "notes/stream.md", "content": "流式写入"},
			}})
			return
		}
		if strings.Contains(strings.Join(toolMsgs, "\n"), "拒绝") {
			writeSSE(w, []string{"已", "取", "消。"}, nil)
			return
		}
		writeSSE(w, []string{"已", "写入", "完成。"}, nil)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestStreamingHITLApproveAndReject 验证流式 Runner 下:
// 工具调用以流式事件返回仍然能正确触发审批中断, 恢复后的回答按增量回调, 拼接后等于最终答案。
func TestStreamingHITLApproveAndReject(t *testing.T) {
	for _, tc := range []struct {
		name     string
		approve  bool
		wantFile bool
		wantText string
	}{
		{"流式批准", true, true, "已写入完成。"},
		{"流式拒绝", false, false, "已取消。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &streamingFakeModel{}
			srv := model.start(t)

			root := t.TempDir()
			cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
			store := agent.CheckPointStoreFor(cfg)
			runner, err := agent.NewStreamingRunnerWithStore(context.Background(), cfg, store)
			if err != nil {
				t.Fatal(err)
			}

			var approvals int
			approver := func(req agent.ApprovalRequest) bool {
				approvals++
				return tc.approve
			}
			var deltas []string
			res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-stream-1",
				"把 流式写入 写入 notes/stream.md", approver, func(s string) { deltas = append(deltas, s) }, nil)
			if err != nil {
				t.Fatalf("流式问答失败: %v", err)
			}
			if approvals != 1 || res.Interrupts != 1 {
				t.Errorf("应审批 1 次, approvals=%d res=%+v", approvals, res)
			}
			if res.Answer != tc.wantText {
				t.Errorf("最终答案应为 %q, 实际 %q", tc.wantText, res.Answer)
			}
			if len(deltas) < 2 {
				t.Errorf("流式模式应按增量多次回调, 实际 %v", deltas)
			}
			if got := strings.Join(deltas, ""); got != tc.wantText {
				t.Errorf("增量拼接应为 %q, 实际 %q", tc.wantText, got)
			}
			model.mu.Lock()
			streams := model.streams
			model.mu.Unlock()
			if streams == 0 {
				t.Error("请求应使用 stream=true")
			}

			_, statErr := os.Stat(filepath.Join(root, "notes", "stream.md"))
			if tc.wantFile && statErr != nil {
				t.Errorf("批准后文件应存在: %v", statErr)
			}
			if !tc.wantFile && statErr == nil {
				t.Error("拒绝后不应产生文件")
			}
		})
	}
}

// TestAskWithMessagesCarriesHistory 验证多轮对话: 传进去的历史消息会按顺序发给模型。
func TestAskWithMessagesCarriesHistory(t *testing.T) {
	var mu sync.Mutex
	var got []schema.Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []schema.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		mu.Lock()
		got = req.Messages
		mu.Unlock()
		writeChatJSON(w, "第二轮回答", nil)
	}))
	defer srv.Close()

	root := t.TempDir()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	history := []*schema.Message{
		schema.UserMessage("第一轮问题"),
		schema.AssistantMessage("第一轮回答", nil),
		schema.UserMessage("第二轮问题"),
	}
	res, err := agent.AskWithMessages(context.Background(), runner, store, "cp-history-1", history, nil, nil, nil)
	if err != nil {
		t.Fatalf("AskWithMessages 失败: %v", err)
	}
	if res.Answer != "第二轮回答" {
		t.Errorf("答案不对: %q", res.Answer)
	}
	mu.Lock()
	defer mu.Unlock()
	var contents []string
	for _, m := range got {
		if m.Role != schema.System {
			contents = append(contents, string(m.Role)+":"+m.Content)
		}
	}
	want := []string{"user:第一轮问题", "assistant:第一轮回答", "user:第二轮问题"}
	if len(contents) != len(want) {
		t.Fatalf("发给模型的消息应为 %v, 实际 %v", want, contents)
	}
	for i := range want {
		if contents[i] != want[i] {
			t.Errorf("第 %d 条消息应为 %q, 实际 %q", i, want[i], contents[i])
		}
	}
}

func TestAskWithMessagesRejectsEmpty(t *testing.T) {
	cfg := config.Config{APIKey: "k", BaseURL: "http://127.0.0.1:1/v1", Model: "fake", Root: t.TempDir()}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.AskWithMessages(context.Background(), runner, store, "cp-empty", nil, nil, nil, nil); err == nil {
		t.Error("空消息列表应报错")
	}
}
