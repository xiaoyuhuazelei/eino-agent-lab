package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"einoagent/agent"
	"einoagent/config"
)

// TestRunControlBasics 覆盖取消句柄的幂等、nil 安全与「执行前已取消」的短路。
func TestRunControlBasics(t *testing.T) {
	ctrl := agent.NewRunControl()
	ctrl.Cancel()
	ctrl.Cancel() // 重复取消无副作用
	select {
	case <-ctrl.Done():
	default:
		t.Error("Cancel 后 Done 应已关闭")
	}
	if !ctrl.Canceled() {
		t.Error("Cancel 后 Canceled 应为 true")
	}

	// nil 句柄表示不启用取消, 方法均可安全调用
	var nilCtrl *agent.RunControl
	nilCtrl.Cancel()
	if nilCtrl.Canceled() {
		t.Error("nil 句柄 Canceled 应为 false")
	}
	if nilCtrl.Done() != nil {
		t.Error("nil 句柄 Done 应为 nil")
	}

	cfg := config.Config{APIKey: "k", BaseURL: "http://127.0.0.1:1/v1", Model: "fake", Root: t.TempDir()}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	_, err = agent.AskWithApproval(context.Background(), runner, store, "cp-pre-cancel", "问题", nil, nil, ctrl)
	if !errors.Is(err, agent.ErrCanceled) {
		t.Fatalf("执行前已取消应直接返回 ErrCanceled, 实际 %v", err)
	}
	if has, _ := store.Has("cp-pre-cancel"); has {
		t.Error("没有真正执行过, 不应产生 checkpoint")
	}
}

// TestCancelDuringModelThenResume 覆盖: 模型响应很慢时取消 -> 返回 ErrCanceled 且保留 checkpoint ->
// ResumeWithApproval 带着原问题重新调用模型拿到最终答案 -> 删除 checkpoint。
func TestCancelDuringModelThenResume(t *testing.T) {
	started := make(chan struct{})
	abort := make(chan struct{})
	var mu sync.Mutex
	var calls int
	var resumedUsers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// 模拟慢模型: 一直挂起不返回; 取消后由测试关闭 abort 让 handler 退出
			close(started)
			<-abort
			return
		}
		var users []string
		for _, m := range req.Messages {
			if m.Role == "user" {
				users = append(users, m.Content)
			}
		}
		mu.Lock()
		resumedUsers = users
		mu.Unlock()
		writeChatJSON(w, "续跑后的回答", nil)
	}))
	// defer 先于 srv.Close 注册的清理: LIFO 执行, 保证 Close 等待请求前 handler 已被放行
	defer srv.Close()
	defer close(abort)

	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: t.TempDir(), SessionID: "t"}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := agent.NewRunControl()
	type outcome struct {
		res *agent.HITLResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-cancel-model",
			"慢问题", nil, nil, ctrl)
		done <- outcome{res, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("模型请求没有发出")
	}
	ctrl.Cancel()

	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消后 AskWithApproval 没有及时返回")
	}
	if !errors.Is(got.err, agent.ErrCanceled) {
		t.Fatalf("取消后应返回 ErrCanceled, 实际 %v", got.err)
	}
	if !strings.Contains(got.err.Error(), "cp-cancel-model") {
		t.Errorf("错误信息应带 checkpoint ID 方便续跑, 实际 %q", got.err.Error())
	}
	if has, err := store.Has("cp-cancel-model"); err != nil || !has {
		t.Fatalf("取消后应保留 checkpoint, has=%v err=%v", has, err)
	}
	if got.res != nil && got.res.Answer != "" {
		t.Errorf("被取消的回答不应作为最终答案, 实际 %q", got.res.Answer)
	}

	res, err := agent.ResumeWithApproval(context.Background(), runner, store, "cp-cancel-model",
		nil, nil, agent.NewRunControl())
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	if res.Answer != "续跑后的回答" {
		t.Errorf("续跑答案不对: %q", res.Answer)
	}
	if has, _ := store.Has("cp-cancel-model"); has {
		t.Error("续跑成功后应删除 checkpoint")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Errorf("应调用模型 2 次(取消前 + 续跑), 实际 %d", calls)
	}
	if len(resumedUsers) == 0 || resumedUsers[len(resumedUsers)-1] != "慢问题" {
		t.Errorf("续跑应带着原问题 %q, 实际消息 %v", "慢问题", resumedUsers)
	}
}

// TestCancelWhileWaitingApprovalThenResume 覆盖: 工具触发审批中断后, 审批人阻塞等待期间取消 ->
// 审批未作决定不计入批准/拒绝 -> checkpoint 保留 -> 续跑重新弹出审批, 批准后完成并落盘。
func TestCancelWhileWaitingApprovalThenResume(t *testing.T) {
	model := &streamingFakeModel{}
	srv := model.start(t)

	root := t.TempDir()
	cfg := config.Config{APIKey: "test-key", BaseURL: srv.URL, Model: "fake", Root: root, SessionID: "t"}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewStreamingRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := agent.NewRunControl()
	var approvals int
	approver := func(req agent.ApprovalRequest) bool {
		approvals++
		// 模拟审批等待时用户按 Ctrl+C: CLI 的 Approver 用 select 等 ctrl.Done() 后被唤醒返回 false
		go ctrl.Cancel()
		select {
		case <-ctrl.Done():
			return false
		case <-time.After(3 * time.Second):
			return true
		}
	}
	res, err := agent.AskWithApproval(context.Background(), runner, store, "cp-cancel-approval",
		"把 流式写入 写入 notes/stream.md", approver, nil, ctrl)
	if !errors.Is(err, agent.ErrCanceled) {
		t.Fatalf("审批等待中取消应返回 ErrCanceled, 实际 %v", err)
	}
	if res.Interrupts != 0 || res.Rejected != 0 || res.Approved != 0 {
		t.Errorf("取消导致审批未作决定, 不应计入批准/拒绝/中断: %+v", res)
	}
	if approvals != 1 {
		t.Errorf("应请求审批 1 次, 实际 %d", approvals)
	}
	if _, statErr := os.Stat(filepath.Join(root, "notes", "stream.md")); !os.IsNotExist(statErr) {
		t.Errorf("未批准前不应写文件, err=%v", statErr)
	}
	if has, _ := store.Has("cp-cancel-approval"); !has {
		t.Fatal("取消后应保留 checkpoint")
	}

	// 续跑: 隐式恢复重新触发审批, 批准后继续执行
	var resumedApprovals []string
	res2, err := agent.ResumeWithApproval(context.Background(), runner, store, "cp-cancel-approval",
		func(req agent.ApprovalRequest) bool {
			resumedApprovals = append(resumedApprovals, req.Tool)
			return true
		}, nil, agent.NewRunControl())
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	if len(resumedApprovals) != 1 || resumedApprovals[0] != "write_file" {
		t.Errorf("续跑应重新请求一次 write_file 审批, 实际 %v", resumedApprovals)
	}
	if res2.Interrupts != 1 || res2.Approved != 1 {
		t.Errorf("续跑审批统计不对: %+v", res2)
	}
	if res2.Answer != "已写入完成。" {
		t.Errorf("续跑答案不对: %q", res2.Answer)
	}
	if body, err := os.ReadFile(filepath.Join(root, "notes", "stream.md")); err != nil || string(body) != "流式写入" {
		t.Errorf("批准后应写入文件, body=%q err=%v", body, err)
	}
	if has, _ := store.Has("cp-cancel-approval"); has {
		t.Error("续跑成功后应删除 checkpoint")
	}
}

// TestResumeMissingCheckpoint 对不存在的 checkpoint 续跑应明确报错, 不进入模型调用。
func TestResumeMissingCheckpoint(t *testing.T) {
	cfg := config.Config{APIKey: "k", BaseURL: "http://127.0.0.1:1/v1", Model: "fake", Root: t.TempDir()}
	store := agent.CheckPointStoreFor(cfg)
	runner, err := agent.NewRunnerWithStore(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	_, err = agent.ResumeWithApproval(context.Background(), runner, store, "cp-missing", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("不存在的 checkpoint 应报错, 实际 %v", err)
	}
}
