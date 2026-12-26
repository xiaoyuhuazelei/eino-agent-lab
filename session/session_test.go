package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreRoundTripAndClear(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	s, err := NewStore(dir, "面试-01")
	if err != nil {
		t.Fatalf("NewStore 失败: %v", err)
	}
	if s.ID() != "面试-01" || !strings.HasSuffix(s.Path(), "面试-01.jsonl") {
		t.Fatalf("ID/Path 不对: %s %s", s.ID(), s.Path())
	}
	if got, err := s.Load(); err != nil || len(got) != 0 {
		t.Fatalf("新会话应为空: %v %v", got, err)
	}

	if err := s.Append(
		Message{Role: RoleUser, Content: "你好"},
		Message{Role: RoleAssistant, Content: "你好, 有什么可以帮你?"},
	); err != nil {
		t.Fatalf("Append 失败: %v", err)
	}
	msgs, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Role != RoleUser || msgs[0].Content != "你好" ||
		msgs[1].Role != RoleAssistant || msgs[1].Content != "你好, 有什么可以帮你?" {
		t.Fatalf("Load 内容不对: %+v", msgs)
	}
	if msgs[0].Time.IsZero() || msgs[1].Time.IsZero() {
		t.Errorf("Append 应自动补时间戳: %+v", msgs)
	}

	// 文件权限应为 0600(只对类 Unix 有意义; Windows 下不强制校验)
	if st, err := os.Stat(s.Path()); err != nil {
		t.Fatal(err)
	} else if st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("会话文件权限过宽: %o", st.Mode().Perm())
	}

	// 重新打开同一 ID 应能读到历史(模拟重启)
	again, err := NewStore(dir, "面试-01")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := again.Load(); len(got) != 2 {
		t.Fatalf("重启后应恢复 2 条消息, 实际 %d", len(got))
	}

	if err := s.Clear(); err != nil {
		t.Fatalf("Clear 失败: %v", err)
	}
	if got, _ := s.Load(); len(got) != 0 {
		t.Fatalf("Clear 后应为空, 实际 %+v", got)
	}
	if err := s.Clear(); err != nil {
		t.Fatalf("重复 Clear 应视为成功: %v", err)
	}
}

func TestStoreRejectsBadID(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"", "../evil", "a/b", `a\b`, ".hidden", "-dash", "a b", strings.Repeat("x", 65)} {
		if _, err := NewStore(dir, id); err == nil {
			t.Errorf("非法会话 ID %q 应被拒绝", id)
		}
	}
	// 确认没有被创建越界文件
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("非法 ID 不应创建文件: %v", entries)
	}
}

func TestLoadSkipsCorruptLines(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, "crash")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Message{Role: RoleUser, Content: "第一条"}); err != nil {
		t.Fatal(err)
	}
	// 模拟崩溃留下的半行 + 未知角色 + 空内容
	f, err := os.OpenFile(s.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{\"role\":\"user\",\"content\":\"半行\n")
	_, _ = f.WriteString("{\"role\":\"system\",\"content\":\"x\"}\n")
	_, _ = f.WriteString("{\"role\":\"assistant\",\"content\":\"\"}\n")
	_ = f.Close()
	if err := s.Append(Message{Role: RoleAssistant, Content: "仍能继续追加"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.Load()
	if err != nil {
		t.Fatalf("损坏行不应让 Load 失败: %v", err)
	}
	if len(got) != 2 || got[0].Content != "第一条" || got[1].Content != "仍能继续追加" {
		t.Fatalf("应保留两条有效消息, 实际 %+v", got)
	}
}

func TestHistoryTrimsByCountAndSize(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "u1"}, {Role: RoleAssistant, Content: "a1"},
		{Role: RoleUser, Content: "u2"}, {Role: RoleAssistant, Content: "a2"},
		{Role: RoleUser, Content: "u3"}, {Role: RoleAssistant, Content: "a3"},
	}

	// 条数限制: 取最后 3 条会落在 assistant(a2) 开头 -> 推到 u3, 共 2 条
	got := History(msgs, 3, 0)
	if len(got) != 2 || got[0].Content != "u3" || got[1].Content != "a3" {
		t.Fatalf("按条数裁剪应以 user 轮次开头: %+v", got)
	}
	// 字符预算: 每条 2 字符, 预算 9 -> 最多 4 条(u2..a3)
	got = History(msgs, 0, 9)
	if len(got) != 4 || got[0].Content != "u2" || got[3].Content != "a3" {
		t.Fatalf("按字符裁剪不对: %+v", got)
	}
	// 单条超预算也至少保留最后一条完整轮次
	got = History([]Message{{Role: RoleUser, Content: "很长的提问"}}, 0, 2)
	if len(got) != 1 || got[0].Content != "很长的提问" {
		t.Fatalf("至少应保留最后一条: %+v", got)
	}
	// 不限制: 拷贝返回全部
	all := History(msgs, 0, 0)
	if len(all) != 6 || all[0].Content != "u1" {
		t.Fatalf("不限制应返回全部: %+v", all)
	}
	// 全是 assistant 的异常数据不应被返回
	if got := History([]Message{{Role: RoleAssistant, Content: "孤立回答"}}, 10, 100); len(got) != 0 {
		t.Fatalf("孤立的 assistant 消息应被丢弃: %+v", got)
	}
}
