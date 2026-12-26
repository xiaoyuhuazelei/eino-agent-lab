package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"einoagent/agent"
)

func TestFileCheckPointStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := agent.NewFileCheckPointStore(dir)
	ctx := context.Background()

	if _, ok, err := store.Get(ctx, "cp-1"); err != nil || ok {
		t.Fatalf("不存在的 checkpoint 应返回 ok=false, 实际 ok=%v err=%v", ok, err)
	}
	if err := store.Set(ctx, "cp-1", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, "cp-1", []byte("second")); err != nil {
		t.Fatal(err)
	}
	data, ok, err := store.Get(ctx, "cp-1")
	if err != nil || !ok || string(data) != "second" {
		t.Fatalf("读取 checkpoint 异常: ok=%v data=%q err=%v", ok, data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cp-1.ckpt")); err != nil {
		t.Errorf("checkpoint 应落成 .ckpt 文件: %v", err)
	}
	if err := store.Delete(ctx, "cp-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.Get(ctx, "cp-1"); ok {
		t.Error("删除后不应再读到")
	}
	if err := store.Delete(ctx, "cp-1"); err != nil {
		t.Errorf("重复删除应视为成功: %v", err)
	}
}

func TestFileCheckPointStoreRejectsBadID(t *testing.T) {
	parent := t.TempDir()
	store := agent.NewFileCheckPointStore(filepath.Join(parent, "ckpt"))
	for _, id := range []string{"", "../evil", "a/b", `a\b`, ".hidden", strings.Repeat("x", 200)} {
		if err := store.Set(context.Background(), id, []byte("x")); err == nil {
			t.Errorf("Set 应拒绝非法 ID %q", id)
		}
		if _, _, err := store.Get(context.Background(), id); err == nil {
			t.Errorf("Get 应拒绝非法 ID %q", id)
		}
		if err := store.Delete(context.Background(), id); err == nil {
			t.Errorf("Delete 应拒绝非法 ID %q", id)
		}
	}
	// 确认没有任何文件写到存储目录之外
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "ckpt" {
			t.Errorf("出现了越界文件 %s", e.Name())
		}
	}
}
