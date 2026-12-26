package agent_test

import (
	"context"
	"encoding/json"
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

// fakeToolCall 描述假模型要发起的一次工具调用。
type fakeToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// writeChatJSON 把 OpenAI 兼容格式的响应编码回给 eino 的 openai ChatModel。
func writeChatJSON(w http.ResponseWriter, content string, calls []fakeToolCall) {
	w.Header().Set("Content-Type", "application/json")
	msg := map[string]any{"role": "assistant", "content": content}
	finish := "stop"
	if len(calls) > 0 {
		var tcs []any
		for _, c := range calls {
			raw, _ := json.Marshal(c.Args)
			tcs = append(tcs, map[string]any{
				"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": string(raw)},
			})
		}
		msg["tool_calls"] = tcs
		finish = "tool_calls"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "chatcmpl-fake", "object": "chat.completion", "created": 1, "model": "fake",
		"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": msg}},
		"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 8, "total_tokens": 28},
	})
}

// hitlFakeModel 第一次请求返回预设工具调用, 之后记录收到的工具结果并按结果给出中文回答。
type hitlFakeModel struct {
	firstCalls []fakeToolCall
	mu         sync.Mutex
	calls      int
	toolNames  []string
	toolSeen   []string
}

func (m *hitlFakeModel) start(t *testing.T) *httptest.Server {
	t.Helper()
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
		m.mu.Lock()
		m.calls++
		n := m.calls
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
			m.toolSeen = toolMsgs
		}
		m.mu.Unlock()

		if n == 1 {
			writeChatJSON(w, "", m.firstCalls)
			return
		}
		joined := strings.Join(toolMsgs, "\n")
		if strings.Contains(joined, "拒绝") {
			writeChatJSON(w, "好的, 写入已取消, 没有改动任何文件。", nil)
			return
		}
		writeChatJSON(w, "已按要求写入文件。", nil)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestHITLWriteFileApproveAndReject 覆盖 HITL 主干:
// 写文件工具先中断(文件尚未创建) -> 人工批准/拒绝 -> 从 checkpoint 恢复 ->
// 批准则落盘并把结果回传模型, 拒绝则不产生文件且模型收到拒绝说明。
func TestHITLWriteFileApproveAndReject(t *testing.T) {
	for _, tc := range []struct {
		name          string
		approve       bool
		wantFile      bool
		wantAnswer    string
		wantToolReply string
	}{
		{"批准执行", true, true, "已按要求写入文件。", "已新建 notes/hello.md"},
		{"拒绝执行", false, false, "好的, 写入已取消, 没有改动任何文件。", "拒绝"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &hitlFakeModel{firstCalls: []fakeToolCall{{
				ID: "call_write", Name: "write_file",
				Args: map[string]any{"path": "notes/hello.md", "content": "# 你好\nHITL 测试"},
			}}}
			srv := model.start(t)

			root := t.TempDir()
			cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
			store := agent.CheckPointStoreFor(cfg)
			runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
			if err != nil {
				t.Fatal(err)
			}

			var approvals []agent.ApprovalRequest
			approver := func(req agent.ApprovalRequest) bool {
				approvals = append(approvals, req)
				return tc.approve
			}
			var streamed []string
			res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-hitl-1",
				"把 # 你好 / HITL 测试 写入 notes/hello.md", approver, func(s string) { streamed = append(streamed, s) }, nil)
			if err != nil {
				t.Fatalf("AskWithApproval 失败: %v", err)
			}

			if res.Interrupts != 1 || res.Approved != boolInt(tc.approve) || res.Rejected != boolInt(!tc.approve) {
				t.Errorf("审批统计不对: %+v", res)
			}
			if len(approvals) != 1 {
				t.Fatalf("应请求审批 1 次, 实际 %d: %+v", len(approvals), approvals)
			}
			got := approvals[0]
			if got.Tool != "write_file" || !strings.Contains(got.Args, "notes/hello.md") || got.Reason == "" {
				t.Errorf("审批请求信息不完整: %+v", got)
			}
			if res.Answer != tc.wantAnswer {
				t.Errorf("最终回答应为 %q, 实际 %q", tc.wantAnswer, res.Answer)
			}
			if len(streamed) == 0 || streamed[len(streamed)-1] != tc.wantAnswer {
				t.Errorf("onMessage 应回调最终回答, 实际 %v", streamed)
			}
			if !contains(model.toolNames, "write_file") || !contains(model.toolNames, "publish_note") {
				t.Errorf("模型请求应声明写/发布工具, 实际 %v", model.toolNames)
			}
			if len(model.toolSeen) == 0 || !strings.Contains(model.toolSeen[0], tc.wantToolReply) {
				t.Errorf("模型收到的工具结果应包含 %q, 实际 %v", tc.wantToolReply, model.toolSeen)
			}

			_, statErr := os.Stat(filepath.Join(root, "notes", "hello.md"))
			if tc.wantFile {
				if statErr != nil {
					t.Fatalf("批准后文件应存在: %v", statErr)
				}
				body, err := os.ReadFile(filepath.Join(root, "notes", "hello.md"))
				if err != nil || string(body) != "# 你好\nHITL 测试" {
					t.Errorf("文件内容不对: %q err=%v", body, err)
				}
			} else {
				if !os.IsNotExist(statErr) {
					t.Errorf("拒绝后不应创建文件, stat err=%v", statErr)
				}
				if _, err := os.Stat(filepath.Join(root, "notes")); !os.IsNotExist(err) {
					t.Errorf("拒绝后不应创建 notes 目录, err=%v", err)
				}
			}
			if _, ok, _ := store.Get(context.Background(), "cp-hitl-1"); ok {
				t.Error("正常完成后应清理 checkpoint 文件")
			}
			if model.calls != 2 {
				t.Errorf("期望 2 次模型调用(中断前 + 恢复后), 实际 %d", model.calls)
			}
		})
	}
}

// TestHITLMultipleInterruptsMixedDecisions 一条 assistant 消息里同时请求两个副作用工具:
// 批准 write_file、拒绝 publish_note; 两者互不影响, 且模型能同时看到两份结果。
func TestHITLMultipleInterruptsMixedDecisions(t *testing.T) {
	model := &hitlFakeModel{firstCalls: []fakeToolCall{
		{ID: "call_write", Name: "write_file", Args: map[string]any{"path": "notes/one.md", "content": "one"}},
		{ID: "call_publish", Name: "publish_note", Args: map[string]any{"title": "测试笔记", "content": "body"}},
	}}
	srv := model.start(t)

	root := t.TempDir()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}

	var approved, rejected []string
	approver := func(req agent.ApprovalRequest) bool {
		if req.Tool == "write_file" {
			approved = append(approved, req.Tool)
			return true
		}
		rejected = append(rejected, req.Tool)
		return false
	}
	res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-hitl-2",
		"写 notes/one.md 并发布一篇笔记", approver, nil, nil)
	if err != nil {
		t.Fatalf("AskWithApproval 失败: %v", err)
	}
	if res.Interrupts != 2 || res.Approved != 1 || res.Rejected != 1 {
		t.Errorf("应为 2 次中断(批准 1 拒绝 1), 实际 %+v", res)
	}
	if len(approved) != 1 || len(rejected) != 1 {
		t.Errorf("两个工具都应各请求一次审批, approved=%v rejected=%v", approved, rejected)
	}

	if body, err := os.ReadFile(filepath.Join(root, "notes", "one.md")); err != nil || string(body) != "one" {
		t.Errorf("被批准的 write_file 应落盘, content=%q err=%v", body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", "测试笔记.md")); !os.IsNotExist(err) {
		t.Errorf("被拒绝的 publish_note 不应创建笔记, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", "published.log")); !os.IsNotExist(err) {
		t.Errorf("被拒绝的 publish_note 不应写发布日志, err=%v", err)
	}

	joined := strings.Join(model.toolSeen, "\n")
	if !strings.Contains(joined, "已新建 notes/one.md") || !strings.Contains(joined, "拒绝") {
		t.Errorf("模型应同时看到成功与拒绝两份工具结果, 实际 %q", joined)
	}
	if _, ok, _ := store.Get(context.Background(), "cp-hitl-2"); ok {
		t.Error("正常完成后应清理 checkpoint 文件")
	}
}

// TestHITLDefaultRejectWithoutApprover 没提供审批人时按安全默认处理: 拒绝且不落盘。
func TestHITLDefaultRejectWithoutApprover(t *testing.T) {
	model := &hitlFakeModel{firstCalls: []fakeToolCall{{
		ID: "call_write", Name: "write_file", Args: map[string]any{"path": "notes/x.md", "content": "x"},
	}}}
	srv := model.start(t)

	root := t.TempDir()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-hitl-3", "写文件", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Interrupts != 1 || res.Rejected != 1 || res.Approved != 0 {
		t.Errorf("未提供审批人应默认拒绝, 实际 %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", "x.md")); !os.IsNotExist(err) {
		t.Errorf("默认拒绝时不应写文件, err=%v", err)
	}
}

// TestHITLRequiresStore 没有 checkpoint 存储时无法安全恢复, 应直接报错。
func TestHITLRequiresStore(t *testing.T) {
	if _, err := agent.AskWithApproval(context.Background(), nil, nil, "cp", "q", nil, nil, nil); err == nil {
		t.Error("缺少 runner/store 应报错")
	}
	root := t.TempDir()
	cfg := config.Config{APIKey: "k", BaseURL: "http://127.0.0.1:1", Model: "fake", Root: root}
	if _, err := agent.AskWithApproval(context.Background(), nil, agent.CheckPointStoreFor(cfg), "cp", "q", nil, nil, nil); err == nil {
		t.Error("缺少 runner 应报错")
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
