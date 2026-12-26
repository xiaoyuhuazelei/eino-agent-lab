package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// 审批恢复时通过 ResumeWithParams 传给工具的决策值。
const (
	DecisionApprove = "approve"
	DecisionReject  = "reject"
)

// ApprovalRequest 是工具中断时展示给审批人(CLI/前端)的信息, 通过 InterruptCtx.Info 透出。
type ApprovalRequest struct {
	Tool   string `json:"tool"`
	Args   string `json:"args"`
	Reason string `json:"reason"`
}

// ApprovalState 是随 checkpoint 持久化的内部状态: 记录被挂起的工具与参数, 恢复时核对。
// 需要注册给 gob, 因为中断 state 以 any 形式存进 checkpoint。
type ApprovalState struct {
	Tool string `json:"tool"`
	Args string `json:"args"`
}

func init() {
	// checkpoint 用 gob 序列化中断上下文与状态, 两个通过 any 存的结构都要注册。
	schema.RegisterName[ApprovalRequest]("_einoagent_approval_request")
	schema.RegisterName[ApprovalState]("_einoagent_approval_state")
}

// Approver 是人工审批回调: 返回 true 批准执行, false 拒绝(工具不执行, 不产生副作用)。
type Approver func(req ApprovalRequest) bool

// HITLResult 是一轮带审批问答的结果。
type HITLResult struct {
	Answer     string // 最终 assistant 文本
	Interrupts int    // 触发的审批中断次数
	Approved   int    // 批准次数
	Rejected   int    // 拒绝次数
}

// RequireApproval 返回工具审批中间件:
//   - 只有 tools 里列出的工具需要审批, 其他工具直接透传;
//   - 第一次执行命中工具时, 不执行工具, 而是 StatefulInterrupt 挂起并保存 ApprovalState;
//   - Resume 时若自己被指定为目标, 按 resume data(approve/reject)放行或返回拒绝说明;
//   - 若恢复的是同批其他中断点, 自己重新挂起, 直到被显式审批。
func RequireApproval(reason string, tools ...string) compose.ToolMiddleware {
	guarded := make(map[string]bool, len(tools))
	for _, name := range tools {
		guarded[name] = true
	}
	return compose.ToolMiddleware{
		Invokable: func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
			return func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
				if !guarded[in.Name] {
					return next(ctx, in)
				}
				req := ApprovalRequest{Tool: in.Name, Args: in.Arguments, Reason: reason}
				wasInterrupted, _, state := tool.GetInterruptState[ApprovalState](ctx)
				if !wasInterrupted {
					// 首次执行: 只挂起, 不产生任何副作用
					return nil, tool.StatefulInterrupt(ctx, req, ApprovalState{Tool: in.Name, Args: in.Arguments})
				}
				isTarget, hasData, decision := tool.GetResumeContext[string](ctx)
				if !isTarget {
					// 恢复的是别的中断点, 本次审批还没被处理, 继续挂起
					return nil, tool.StatefulInterrupt(ctx, req, state)
				}
				if !hasData {
					return nil, fmt.Errorf("审批恢复缺少决定 (期望 %q 或 %q)", DecisionApprove, DecisionReject)
				}
				switch decision {
				case DecisionApprove:
					return next(ctx, in)
				case DecisionReject:
					// 拒绝不是错误: 把说明作为工具结果喂回模型, 让模型如实告知用户
					return &compose.ToolOutput{Result: fmt.Sprintf(
						"用户拒绝了 %s 的执行, 未产生任何文件改动。请如实告知用户该操作已取消, 不要再次重试同一操作。", in.Name)}, nil
				default:
					return nil, fmt.Errorf("未知审批决定 %q (期望 %q 或 %q)", decision, DecisionApprove, DecisionReject)
				}
			}
		},
	}
}

type pendingApproval struct {
	id  string // InterruptCtx.ID, 恢复时作为 Targets 的 key
	req ApprovalRequest
}

// AskWithApproval 执行一轮问答, 自动处理中间的工具审批中断:
//
//	Query -> 收到 InterruptCtx -> 逐个人工审批(Approver) -> ResumeWithParams(approve/reject) -> 直到最终回答
//
// cpID 是本次执行的 checkpoint 键(需符合 FileCheckPointStore 的 ID 规则)。
// 正常完成后会删除对应 checkpoint; 出错或被取消时保留现场便于排查与 --resume 续跑。
//
// onMessage 是回答文本回调: 非流式 Runner 每收到一条 assistant 消息回调一次完整文本;
// 流式 Runner(RunnerConfig.EnableStreaming=true)按增量片段回调, 拼接起来才是完整文本。
// 无论是否流式, 最终完整文本都在 HITLResult.Answer 里。
//
// ctrl 可为 nil(不启用外部取消); 传入 *RunControl 后, 调用 ctrl.Cancel() 会优雅取消本轮,
// 返回满足 errors.Is(err, ErrCanceled) 的错误, checkpoint 保留。
func AskWithApproval(ctx context.Context, runner *adk.Runner, store adk.CheckPointStore, cpID, question string,
	approver Approver, onMessage func(string), ctrl *RunControl, opts ...adk.AgentRunOption) (*HITLResult, error) {
	return AskWithMessages(ctx, runner, store, cpID, []*schema.Message{schema.UserMessage(question)}, approver, onMessage, ctrl, opts...)
}

// AskWithMessages 与 AskWithApproval 相同, 但直接接收完整对话历史(多轮会话:
// 依次 user/assistant/user... 的消息列表, 最后一条是本轮用户输入)。
func AskWithMessages(ctx context.Context, runner *adk.Runner, store adk.CheckPointStore, cpID string,
	msgs []*schema.Message, approver Approver, onMessage func(string), ctrl *RunControl, opts ...adk.AgentRunOption) (*HITLResult, error) {
	if err := validateRunParams(runner, store, cpID); err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, errors.New("对话消息不能为空")
	}
	start := func(runOpts []adk.AgentRunOption) (*adk.AsyncIterator[*adk.AgentEvent], error) {
		return runner.Run(ctx, msgs, runOpts...), nil
	}
	return runApprovalLoop(ctx, runner, store, cpID, start, approver, onMessage, ctrl, opts...)
}

// ResumeWithApproval 从 checkpoint 续跑被取消/中断的问答:
//   - 先 Runner.Resume(隐式恢复) 让未决的业务中断(审批/工具)重新触发, 再逐个交给 Approver;
//   - 审批后 ResumeWithParams 继续执行到最终回答;
//   - 正常结束删除 checkpoint; 再次被取消则保留 checkpoint 可继续续跑。
func ResumeWithApproval(ctx context.Context, runner *adk.Runner, store adk.CheckPointStore, cpID string,
	approver Approver, onMessage func(string), ctrl *RunControl, opts ...adk.AgentRunOption) (*HITLResult, error) {
	if err := validateRunParams(runner, store, cpID); err != nil {
		return nil, err
	}
	if _, ok, err := store.Get(ctx, cpID); err != nil {
		return nil, fmt.Errorf("读取 checkpoint 失败: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("checkpoint %q 不存在", cpID)
	}
	start := func(runOpts []adk.AgentRunOption) (*adk.AsyncIterator[*adk.AgentEvent], error) {
		return runner.Resume(ctx, cpID, runOpts...)
	}
	return runApprovalLoop(ctx, runner, store, cpID, start, approver, onMessage, ctrl, opts...)
}

func validateRunParams(runner *adk.Runner, store adk.CheckPointStore, cpID string) error {
	if runner == nil {
		return errors.New("runner 不能为空")
	}
	if store == nil {
		return errors.New("HITL 需要 CheckPointStore 保存中断现场")
	}
	if cpID == "" {
		return errors.New("checkpoint ID 不能为空")
	}
	return nil
}

// agentStarter 启动一次执行(Run / Resume / ResumeWithParams)并返回事件迭代器。
type agentStarter func(runOpts []adk.AgentRunOption) (*adk.AsyncIterator[*adk.AgentEvent], error)

// runApprovalLoop 是 Ask 与 Resume 共用的「执行 -> 审批 -> 恢复」循环。
func runApprovalLoop(ctx context.Context, runner *adk.Runner, store adk.CheckPointStore, cpID string,
	start agentStarter, approver Approver, onMessage func(string), ctrl *RunControl, opts ...adk.AgentRunOption) (*HITLResult, error) {
	res := &HITLResult{}
	baseOpts := make([]adk.AgentRunOption, 0, len(opts)+1)
	baseOpts = append(baseOpts, opts...)
	baseOpts = append(baseOpts, adk.WithCheckPointID(cpID))

	for {
		iter, err := startWithCancel(ctx, start, baseOpts, ctrl)
		if err != nil {
			if errors.Is(err, ErrCanceled) || ctrl.Canceled() {
				return res, canceledError(cpID, err)
			}
			return res, err
		}
		pending, interrupted, err := consumeHITL(iter, res, onMessage)
		ctrl.detachCancel()
		if ctrl.Canceled() && (err != nil || interrupted) {
			// 取消可能表现为 CancelError、ErrStreamCanceled 或中断点被吸收成 CancelError;
			// 统一归一成 ErrCanceled, checkpoint 已由 Runner 在取消/中断时落盘。
			// 若这次执行已经正常跑完(无错误也未中断), 则仍按成功返回, 避免把完整回答误判成取消。
			return res, canceledError(cpID, err)
		}
		if err != nil {
			return res, err
		}
		if !interrupted {
			break
		}
		if len(pending) == 0 {
			return res, errors.New("检测到中断, 但没有可识别的审批请求")
		}
		targets := make(map[string]any, len(pending))
		for _, p := range pending {
			if ctrl.Canceled() {
				return res, canceledError(cpID, nil)
			}
			approved := false
			if approver != nil {
				approved = approver(p.req)
			}
			// Approver 可能因 Ctrl+C 提前返回: 此时不把「未作决定」当成拒绝, 直接保留现场退出。
			if ctrl.Canceled() {
				return res, canceledError(cpID, nil)
			}
			res.Interrupts++
			if approved {
				res.Approved++
				targets[p.id] = DecisionApprove
			} else {
				res.Rejected++
				targets[p.id] = DecisionReject
			}
		}
		resumeTargets := targets
		start = func(runOpts []adk.AgentRunOption) (*adk.AsyncIterator[*adk.AgentEvent], error) {
			return runner.ResumeWithParams(ctx, cpID, &adk.ResumeParams{Targets: resumeTargets}, runOpts...)
		}
	}

	// 正常结束: 清理本次 checkpoint(失败不影响结果)
	if del, ok := store.(interface {
		Delete(context.Context, string) error
	}); ok {
		_ = del.Delete(ctx, cpID)
	}
	return res, nil
}

// startWithCancel 为一次执行挂上独立的 ADK 取消上下文(每次 Run/Resume 都需要新的),
// 并在 ctrl 上登记取消入口; 若执行前已被取消则直接返回 ErrCanceled。
func startWithCancel(ctx context.Context, start agentStarter, baseOpts []adk.AgentRunOption, ctrl *RunControl) (*adk.AsyncIterator[*adk.AgentEvent], error) {
	if ctrl.Canceled() {
		return nil, ErrCanceled
	}
	cancelOpt, cancelFn := adk.WithCancel()
	runOpts := make([]adk.AgentRunOption, 0, len(baseOpts)+1)
	runOpts = append(runOpts, baseOpts...)
	runOpts = append(runOpts, cancelOpt)
	if !ctrl.attachCancel(cancelFn) {
		return nil, ErrCanceled
	}
	iter, err := start(runOpts)
	if err != nil {
		ctrl.detachCancel()
		return nil, err
	}
	return iter, nil
}

// consumeHITL 消费一次运行的事件流, 收集 assistant 文本与待审批中断点。
// 返回的 interrupted 表示本轮是否因中断而暂停(需要在审批后 Resume)。
func consumeHITL(iter *adk.AsyncIterator[*adk.AgentEvent], res *HITLResult, onMessage func(string)) (
	pending []pendingApproval, interrupted bool, err error) {
	seen := make(map[string]bool)
	for {
		ev, ok := iter.Next()
		if !ok {
			return pending, interrupted, nil
		}
		if ev.Err != nil {
			return pending, interrupted, ev.Err
		}
		if ev.Action != nil && ev.Action.Interrupted != nil {
			interrupted = true
			for _, ic := range ev.Action.Interrupted.InterruptContexts {
				req, ok := approvalRequestFromInfo(ic)
				if !ok || seen[ic.ID] {
					continue
				}
				seen[ic.ID] = true
				pending = append(pending, pendingApproval{id: ic.ID, req: req})
			}
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		mo := ev.Output.MessageOutput
		if mo.IsStreaming {
			// 流式事件: assistant 文本按增量回调; 工具结果等其他角色的流不展示, 关闭即可
			text, sErr := drainMessageStream(mo, onMessage)
			if sErr != nil {
				return pending, interrupted, sErr
			}
			if text != "" {
				res.Answer = text
			}
			continue
		}
		msg, msgErr := mo.GetMessage()
		if msgErr != nil {
			return pending, interrupted, msgErr
		}
		if msg == nil || msg.Role != schema.Assistant || msg.Content == "" {
			continue
		}
		res.Answer = msg.Content // 最终回答是最后一轮 assistant 文本
		if onMessage != nil {
			onMessage(msg.Content)
		}
	}
}

// drainMessageStream 消费一条流式消息事件并返回拼接后的完整文本。
// 只有 assistant 角色会把增量交给 onMessage; 工具结果等流式事件直接关闭, 当作文本展示会造成日志噪声。
func drainMessageStream(mo *adk.MessageVariant, onMessage func(string)) (string, error) {
	if mo.MessageStream == nil {
		return "", nil
	}
	defer mo.MessageStream.Close()
	if mo.Role != "" && mo.Role != schema.Assistant {
		return "", nil
	}
	var b strings.Builder
	for {
		chunk, err := mo.MessageStream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return b.String(), err
		}
		if chunk == nil || chunk.Content == "" {
			continue
		}
		if chunk.Role != "" && chunk.Role != schema.Assistant {
			continue
		}
		b.WriteString(chunk.Content)
		if onMessage != nil {
			onMessage(chunk.Content)
		}
	}
	return b.String(), nil
}

// approvalRequestFromInfo 从中断上下文里取出审批请求; 只认我们的 ApprovalRequest,
// 这样框架自身的包装层中断上下文会被自然跳过。
func approvalRequestFromInfo(ic *adk.InterruptCtx) (ApprovalRequest, bool) {
	if ic == nil || ic.Info == nil {
		return ApprovalRequest{}, false
	}
	switch v := ic.Info.(type) {
	case ApprovalRequest:
		return v, v.Tool != ""
	case *ApprovalRequest:
		if v != nil && v.Tool != "" {
			return *v, true
		}
	case map[string]any:
		// 跨进程序列化后 Info 可能退化成 map
		raw, err := json.Marshal(v)
		if err != nil {
			return ApprovalRequest{}, false
		}
		var req ApprovalRequest
		if json.Unmarshal(raw, &req) == nil && req.Tool != "" {
			return req, true
		}
	}
	return ApprovalRequest{}, false
}
