package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"einoagent/config"
)

func TestTokenBudgetNilSafe(t *testing.T) {
	if NewTokenBudget(0) != nil || NewTokenBudget(-1) != nil {
		t.Fatal("limit <= 0 应返回 nil 表示不限")
	}
	var b *TokenBudget
	b.Add(100)
	b.Reset()
	if b.Used() != 0 || b.Limit() != 0 || b.Remaining() != 0 || b.Exhausted() || b.OverBudget() {
		t.Error("nil 预算的所有方法都应安全返回零值")
	}
	if err := b.check(); err != nil {
		t.Errorf("nil 预算不应拦截调用: %v", err)
	}
}

func TestTokenBudgetLimitAndReset(t *testing.T) {
	b := NewTokenBudget(100)
	if b.Limit() != 100 || b.Used() != 0 || b.Remaining() != 100 || b.Exhausted() || b.OverBudget() {
		t.Fatalf("初始状态不对: limit=%d used=%d remaining=%d", b.Limit(), b.Used(), b.Remaining())
	}
	if err := b.check(); err != nil {
		t.Fatalf("未用尽时不应拦截: %v", err)
	}
	b.Add(0)
	b.Add(-5)
	if b.Used() != 0 {
		t.Fatalf("非正数不应累加: %d", b.Used())
	}
	b.Add(60)
	if b.Used() != 60 || b.Exhausted() {
		t.Fatalf("60/100 不应算用尽: used=%d", b.Used())
	}
	b.Add(40)
	if b.Used() != 100 || !b.Exhausted() || b.OverBudget() || b.Remaining() != 0 {
		t.Fatalf("刚好用满时 Exhausted=true 且 OverBudget=false: used=%d", b.Used())
	}
	err := b.check()
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("用尽后 check 应返回 ErrBudgetExceeded, 实际 %v", err)
	}
	if !strings.Contains(err.Error(), "已用 100 / 预算 100") {
		t.Errorf("错误信息应带用量与上限: %v", err)
	}
	b.Add(1)
	if b.Used() != 101 || !b.OverBudget() {
		t.Fatalf("超出后 OverBudget 应为 true: used=%d", b.Used())
	}
	b.Reset()
	if b.Used() != 0 || b.Exhausted() || b.OverBudget() || b.Remaining() != 100 {
		t.Error("Reset 后应恢复到初始状态")
	}
}

func TestRetryConfigSkipsBudgetExceeded(t *testing.T) {
	rc := newModelRetryConfig()
	if rc.MaxRetries != 3 {
		t.Errorf("MaxRetries 应为 3, 实际 %d", rc.MaxRetries)
	}
	ctx := context.Background()
	if rc.IsRetryAble(ctx, fmt.Errorf("包一层: %w", ErrBudgetExceeded)) {
		t.Error("预算用尽不应重试")
	}
	if !rc.IsRetryAble(ctx, errors.New("连接超时")) {
		t.Error("普通错误仍应重试")
	}
}

// scriptState 是 scriptModel 多个派生实例共享的状态(WithTools 会派生新实例)。
type scriptState struct {
	mu          sync.Mutex
	genCalls    int
	streamCalls int
	genResp     *schema.Message
	chunks      []*schema.Message
}

// scriptModel 按脚本返回响应的假 ToolCallingChatModel, 用来精确控制 usage。
type scriptModel struct {
	st    *scriptState
	tools []*schema.ToolInfo
}

func newScriptModel() *scriptModel { return &scriptModel{st: &scriptState{}} }

func (m *scriptModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.st.mu.Lock()
	m.st.genCalls++
	resp := m.st.genResp
	m.st.mu.Unlock()
	if resp == nil {
		return &schema.Message{Role: schema.Assistant, Content: "ok"}, nil
	}
	return resp, nil
}

func (m *scriptModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.st.mu.Lock()
	m.st.streamCalls++
	chunks := append([]*schema.Message(nil), m.st.chunks...)
	m.st.mu.Unlock()
	return schema.StreamReaderFromArray(chunks), nil
}

func (m *scriptModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return &scriptModel{st: m.st, tools: append([]*schema.ToolInfo(nil), tools...)}, nil
}

func usageMsg(content string, prompt, completion, total int) *schema.Message {
	return &schema.Message{
		Role:    schema.Assistant,
		Content: content,
		ResponseMeta: &schema.ResponseMeta{
			Usage: &schema.TokenUsage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total},
		},
	}
}

func TestBudgetModelGenerate(t *testing.T) {
	raw := newScriptModel()
	raw.st.genResp = usageMsg("回答", 40, 20, 60) // 每次 60 tokens
	b := NewTokenBudget(100)
	wrapped := wrapModelWithBudget(raw, b)

	ctx := context.Background()
	if _, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("q")}); err != nil {
		t.Fatalf("第 1 次调用应放行: %v", err)
	}
	if b.Used() != 60 || b.Exhausted() {
		t.Fatalf("第 1 次后应记 60: used=%d", b.Used())
	}
	if _, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("q")}); err != nil {
		t.Fatalf("第 2 次调用(60 < 100)应放行: %v", err)
	}
	if b.Used() != 120 || !b.Exhausted() || !b.OverBudget() {
		t.Fatalf("第 2 次后应记 120 且超预算: used=%d", b.Used())
	}
	if _, err := wrapped.Generate(ctx, []*schema.Message{schema.UserMessage("q")}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("第 3 次调用应被拦截, 实际 %v", err)
	}
	if raw.st.genCalls != 2 {
		t.Errorf("被拦截的调用不应发往底层模型, 底层调用次数=%d", raw.st.genCalls)
	}

	// WithTools 派生的模型共享同一份预算, 同样会被拦截
	derived, err := wrapped.WithTools([]*schema.ToolInfo{{Name: "calculator"}})
	if err != nil {
		t.Fatal(err)
	}
	if sm, ok := derived.(*budgetModel); !ok || sm.b != b {
		t.Fatal("WithTools 派生的模型应共享同一个预算对象")
	}
	if _, err := derived.Generate(ctx, []*schema.Message{schema.UserMessage("q")}); !errors.Is(err, ErrBudgetExceeded) {
		t.Errorf("派生模型也应受预算约束, 实际 %v", err)
	}
	if raw.st.genCalls != 2 {
		t.Errorf("派生模型被拦截时也不应触达底层, 底层调用次数=%d", raw.st.genCalls)
	}
}

func TestBudgetModelStream(t *testing.T) {
	raw := newScriptModel()
	raw.st.chunks = []*schema.Message{
		{Role: schema.Assistant, Content: "你"},
		{Role: schema.Assistant, Content: "好", ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 40, CompletionTokens: 20, TotalTokens: 60}}},
		// 末帧重复带同一个 usage(部分实现会这样): 只应计一次
		{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 40, CompletionTokens: 20, TotalTokens: 60}}},
	}
	b := NewTokenBudget(100)
	wrapped := wrapModelWithBudget(raw, b)

	sr, err := wrapped.Stream(context.Background(), []*schema.Message{schema.UserMessage("q")})
	if err != nil {
		t.Fatalf("流式调用失败: %v", err)
	}
	var text strings.Builder
	for {
		chunk, rErr := sr.Recv()
		if rErr != nil {
			break
		}
		text.WriteString(chunk.Content)
	}
	sr.Close()
	if text.String() != "你好" {
		t.Errorf("流式内容应原样透传, 实际 %q", text.String())
	}
	if b.Used() != 60 {
		t.Fatalf("流式 usage 应只计一次 60, 实际 %d", b.Used())
	}
	if b.Exhausted() {
		t.Fatal("60 < 100 不应算用尽")
	}

	// 第二次流: 60 + 50 = 110 超预算; 答案已完整返回, 但下一次调用会被拦截
	raw.st.chunks = []*schema.Message{
		{Role: schema.Assistant, Content: "完"},
		{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 30, CompletionTokens: 20}}}, // 没填 total, 用 prompt+completion 补算
	}
	sr2, err := wrapped.Stream(context.Background(), []*schema.Message{schema.UserMessage("q")})
	if err != nil {
		t.Fatalf("第 2 次流式调用应放行: %v", err)
	}
	for {
		if _, rErr := sr2.Recv(); rErr != nil {
			break
		}
	}
	sr2.Close()
	if b.Used() != 110 || !b.OverBudget() {
		t.Fatalf("第 2 次流式后应记 110 且超预算: used=%d", b.Used())
	}
	if _, err := wrapped.Stream(context.Background(), []*schema.Message{schema.UserMessage("q")}); !errors.Is(err, ErrBudgetExceeded) {
		t.Errorf("预算用尽后 Stream 应被拦截, 实际 %v", err)
	}
	if raw.st.streamCalls != 2 {
		t.Errorf("被拦截的 Stream 不应触达底层模型, 底层 stream 次数=%d", raw.st.streamCalls)
	}
}

// loopModel 每次都返回同一个工具的调用请求(消耗固定 token), 用来验证预算能打断 ReAct 工具循环。
type loopModel struct {
	mu    sync.Mutex
	calls int
	usage int
}

func (m *loopModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	return &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			ID:       fmt.Sprintf("call-%d", n),
			Type:     "function",
			Function: schema.FunctionCall{Name: "calculator", Arguments: `{"a":1,"b":2,"op":"+"}`},
		}},
		ResponseMeta: &schema.ResponseMeta{
			Usage: &schema.TokenUsage{PromptTokens: m.usage - 1, CompletionTokens: 1, TotalTokens: m.usage},
		},
	}, nil
}

func (m *loopModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("loopModel 只支持非流式")
}

func (m *loopModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func TestBudgetStopsAgentToolLoop(t *testing.T) {
	ctx := context.Background()
	fake := &loopModel{usage: 60}
	budget := NewTokenBudget(100)

	aw, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:             "budget-tester",
		Description:      "预算测试",
		Instruction:      "算数",
		Model:            wrapModelWithBudget(fake, budget),
		MaxIterations:    8,
		ToolsConfig:      adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{NewCalculatorTool()}}},
		ModelRetryConfig: newModelRetryConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Root: t.TempDir()}
	store := CheckPointStoreFor(cfg)
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: aw, CheckPointStore: store})

	_, runErr := AskWithApproval(ctx, runner, store, "cp-budget-loop", "1+2 等于几", nil, nil, nil)
	if !errors.Is(runErr, ErrBudgetExceeded) {
		t.Fatalf("工具循环应被预算打断并返回 ErrBudgetExceeded, 实际 %v", runErr)
	}
	// 每次 60: 第 1 次(0<100)、第 2 次(60<100)放行, 第 3 次(120>=100)被拦
	if fake.calls != 2 {
		t.Errorf("底层模型应只被调用 2 次, 实际 %d", fake.calls)
	}
	if budget.Used() != 120 || !budget.OverBudget() {
		t.Errorf("应累计 120 tokens, 实际 %d", budget.Used())
	}
}

func TestBudgetAllowsFinishedAnswer(t *testing.T) {
	ctx := context.Background()
	raw := newScriptModel()
	raw.st.genResp = usageMsg("完成", 100, 50, 150)
	budget := NewTokenBudget(100)

	aw, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:             "budget-final",
		Description:      "预算测试",
		Instruction:      "回答",
		Model:            wrapModelWithBudget(raw, budget),
		MaxIterations:    4,
		ModelRetryConfig: newModelRetryConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Root: t.TempDir()}
	store := CheckPointStoreFor(cfg)
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: aw, CheckPointStore: store})

	res, runErr := AskWithApproval(ctx, runner, store, "cp-budget-final", "你好", nil, nil, nil)
	if runErr != nil {
		t.Fatalf("最后一次模型调用直接把回答完整给出时, 应保留回答而非报错: %v", runErr)
	}
	if res.Answer != "完成" {
		t.Errorf("答案应为 完成, 实际 %q", res.Answer)
	}
	if budget.Used() != 150 || !budget.OverBudget() {
		t.Errorf("应记录 150 并标记超预算: used=%d", budget.Used())
	}
}

// writeToolCallSSE 输出一条 OpenAI 流式响应: 发起 calculator 调用, 末帧带 usage(28 tokens)。
func writeToolCallSSE(w http.ResponseWriter, id string) {
	w.Header().Set("Content-Type", "text/event-stream")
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
		return map[string]any{"id": "chatcmpl-budget", "object": "chat.completion.chunk", "created": 1, "model": "fake"}
	}
	f1 := base()
	f1["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}}
	send(f1)
	f2 := base()
	f2["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{
		"index": 0, "id": id, "type": "function",
		"function": map[string]any{"name": "calculator", "arguments": `{"a":1,"b":2,"op":"+"}`},
	}}}, "finish_reason": nil}}
	send(f2)
	f3 := base()
	f3["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}
	f3["usage"] = map[string]any{"prompt_tokens": 20, "completion_tokens": 8, "total_tokens": 28}
	send(f3)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func TestBudgetStopsStreamingToolLoop(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		writeToolCallSSE(w, fmt.Sprintf("call_%d", n))
	}))
	defer srv.Close()

	ctx := context.Background()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	store := CheckPointStoreFor(cfg)
	budget := NewTokenBudget(30) // 每次流式调用 28 tokens: 第 1 次 0<30 放行, 第 2 次 28<30 放行, 第 3 次 56>=30 被拦
	runner, err := newRunner(ctx, cfg, store, true, budget)
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := AskWithApproval(ctx, runner, store, "cp-budget-stream", "一直算", nil, nil, nil)
	if !errors.Is(runErr, ErrBudgetExceeded) {
		t.Fatalf("流式工具循环应被预算打断, 实际 %v", runErr)
	}
	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 2 {
		t.Errorf("被拦截的调用不应发出 HTTP 请求, 服务端命中次数=%d (期望 2)", got)
	}
	if budget.Used() != 56 {
		t.Errorf("流式 usage 应累计 56, 实际 %d", budget.Used())
	}
}
