package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ErrBudgetExceeded 表示一次问答的 token 预算已用尽, 模型调用被拦截(不再发起新的请求)。
var ErrBudgetExceeded = errors.New("token 预算已用尽")

// TokenBudget 记录一轮问答(一次执行)累计消耗的 token, 超过上限后阻止继续调用模型。
//
// 设计要点:
//   - 模型调用前检查: 已用量 >= 上限就直接返回 ErrBudgetExceeded, 不再请求远端;
//   - 模型调用后累加: 从响应的 usage 里取 total_tokens(流式取末尾带 usage 的那一帧);
//   - 零值不可用, 用 NewTokenBudget 构造; limit <= 0 返回 nil 表示不限, 所有方法对 nil 安全;
//   - 支持并发(deep 模式的多个子 Agent 共享同一个预算)。
type TokenBudget struct {
	mu    sync.Mutex
	limit int
	used  int
}

// NewTokenBudget 创建上限为 limit tokens 的预算; limit <= 0 表示不限, 返回 nil。
func NewTokenBudget(limit int) *TokenBudget {
	if limit <= 0 {
		return nil
	}
	return &TokenBudget{limit: limit}
}

// Limit 返回预算上限; nil(不限)或未初始化时返回 0。
func (b *TokenBudget) Limit() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// Used 返回本轮已累计消耗的 token。
func (b *TokenBudget) Used() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining 返回剩余 token(不会小于 0)。
func (b *TokenBudget) Remaining() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.limit {
		return 0
	}
	return b.limit - b.used
}

// Exhausted 表示预算已用尽(已用量 >= 上限), 下一次模型调用会被拦截。
func (b *TokenBudget) Exhausted() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used >= b.limit
}

// OverBudget 表示本轮实际用量已经超出上限(通常是最后一帧回答本身把用量推过了线)。
func (b *TokenBudget) OverBudget() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used > b.limit
}

// Add 累加 token 用量; 非正数忽略。
func (b *TokenBudget) Add(n int) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.used += n
	b.mu.Unlock()
}

// Reset 把已用量清零(每轮问答复用同一个预算对象时调用)。
func (b *TokenBudget) Reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.used = 0
	b.mu.Unlock()
}

// check 在发起模型调用前检查预算是否还够。
func (b *TokenBudget) check() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.limit {
		return fmt.Errorf("%w: 已用 %d / 预算 %d tokens, 已停止继续调用模型", ErrBudgetExceeded, b.used, b.limit)
	}
	return nil
}

// wrapModelWithBudget 用预算装饰 ToolCallingChatModel; budget 为 nil 时原样返回。
func wrapModelWithBudget(m model.ToolCallingChatModel, b *TokenBudget) model.ToolCallingChatModel {
	if b == nil || m == nil {
		return m
	}
	return &budgetModel{inner: m, b: b}
}

// budgetModel 在模型调用前后做预算检查与用量累加, 其余行为全部委托给底层模型。
// 每次 WithTools 派生出的新模型共享同一个预算对象(deep 模式各子 Agent 合计用量)。
type budgetModel struct {
	inner model.ToolCallingChatModel
	b     *TokenBudget
}

func (m *budgetModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if err := m.b.check(); err != nil {
		return nil, err
	}
	out, err := m.inner.Generate(ctx, in, opts...)
	if err == nil {
		m.b.Add(messageTokens(out))
	}
	return out, err
}

func (m *budgetModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	if err := m.b.check(); err != nil {
		return nil, err
	}
	sr, err := m.inner.Stream(ctx, in, opts...)
	if err != nil || sr == nil {
		return sr, err
	}
	// 流式响应里 usage 通常只在最后一帧(或靠后的一帧)给出; 用 Convert 透传每一帧,
	// 看到更大的累计用量时把差值记进预算, 避免同一用量在多帧重复出现时被重复累加。
	recorded := 0
	return schema.StreamReaderWithConvert(sr, func(msg *schema.Message) (*schema.Message, error) {
		if total := messageTokens(msg); total > recorded {
			m.b.Add(total - recorded)
			recorded = total
		}
		return msg, nil
	}), nil
}

func (m *budgetModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := m.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &budgetModel{inner: inner, b: m.b}, nil
}

// IsCallbacksEnabled 透传底层模型的回调开关。框架靠它判断模型是否已经自己上报 callbacks:
// 若不实现这个接口, 框架会给包装后的模型再套一层自动回调, 每次调用会多记一条 ChatModel span,
// 导致 trace 的模型调用次数翻倍、Langfuse 也多出一层重复的模型记录。
func (m *budgetModel) IsCallbacksEnabled() bool {
	return components.IsCallbacksEnabled(m.inner)
}

// GetType 透传底层模型的类型名(OpenAI 等), 供回调/日志识别真实模型实现。
func (m *budgetModel) GetType() string {
	if t, ok := m.inner.(interface{ GetType() string }); ok {
		return t.GetType()
	}
	return "budgetModel"
}

// messageTokens 取一条模型响应的 token 总量; 只带 prompt/completion 没填 total 时自行相加。
func messageTokens(msg *schema.Message) int {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return 0
	}
	u := msg.ResponseMeta.Usage
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.PromptTokens + u.CompletionTokens
}

// newModelRetryConfig 返回默认的指数退避重试配置(最多重试 3 次)。
// 预算用尽不是瞬时故障, 重试只会白白等待, 因此不重试 ErrBudgetExceeded。
func newModelRetryConfig() *adk.ModelRetryConfig {
	return &adk.ModelRetryConfig{
		MaxRetries: 3,
		IsRetryAble: func(_ context.Context, err error) bool {
			return !errors.Is(err, ErrBudgetExceeded)
		},
	}
}
