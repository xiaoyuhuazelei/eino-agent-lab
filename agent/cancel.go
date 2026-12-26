package agent

import (
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/adk"
)

// ErrCanceled 表示一轮问答被调用方主动取消(例如 CLI 收到 Ctrl+C)。
// 取消时 checkpoint 会保留, 可调用 ResumeWithApproval 或 CLI --resume 续跑。
var ErrCanceled = errors.New("问答已取消")

// RunControl 让调用方在另一个协程请求取消当前问答(CLI 的 Ctrl+C 就调用它)。
// nil 合法(表示不启用取消); 零值可直接使用。
//
// 取消分两个阶段生效:
//   - Agent 正在执行: 调用 ADK 的优雅取消(CancelImmediate), Runner 保存 checkpoint 并发出 CancelError;
//   - 正在等人工审批(执行已暂停): 仅关闭 Done(), 让 Approver 从阻塞等待中醒来, checkpoint 保持中断现场。
type RunControl struct {
	mu       sync.Mutex
	cancel   adk.AgentCancelFunc // 当前执行阶段的 ADK 取消函数; 等待审批阶段为 nil
	done     chan struct{}       // Cancel 时关闭, 供 Approver 等阻塞点 select
	canceled bool
}

// NewRunControl 创建一个可用的取消句柄(等价于 &RunControl{})。
func NewRunControl() *RunControl { return &RunControl{} }

// Done 返回一个在 Cancel 后关闭的 channel, 供 Approver 等等待点 select; nil 接收者表示不启用取消。
func (c *RunControl) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		c.done = make(chan struct{})
	}
	return c.done
}

// Canceled 报告是否已请求取消; nil 接收者返回 false。
func (c *RunControl) Canceled() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canceled
}

// Cancel 请求取消当前问答; 重复调用无副作用。
func (c *RunControl) Cancel() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.canceled {
		c.mu.Unlock()
		return
	}
	c.canceled = true
	if c.done == nil {
		c.done = make(chan struct{})
	}
	close(c.done)
	fn := c.cancel
	c.mu.Unlock()
	if fn != nil {
		// CancelImmediate: 尽快停下(流式模型会被立即截断); WithRecursive: DeepAgent 的子 Agent 一起取消。
		fn(adk.WithAgentCancelMode(adk.CancelImmediate), adk.WithRecursive())
	}
}

// attachCancel 在进入执行阶段前登记 ADK 取消函数; 若此前已请求取消则返回 false(调用方不应再启动执行)。
func (c *RunControl) attachCancel(fn adk.AgentCancelFunc) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return false
	}
	c.cancel = fn
	return true
}

// detachCancel 在离开执行阶段(进入审批等待/正常结束)后清除取消函数。
func (c *RunControl) detachCancel() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancel = nil
	c.mu.Unlock()
}

func canceledError(cpID string, cause error) error {
	if cause != nil && !errors.Is(cause, ErrCanceled) {
		return fmt.Errorf("%w: checkpoint %q 已保留 (%v)", ErrCanceled, cpID, cause)
	}
	return fmt.Errorf("%w: checkpoint %q 已保留", ErrCanceled, cpID)
}
