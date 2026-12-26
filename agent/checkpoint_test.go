package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestFileCheckPointStoreListHasLatest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "checkpoints")
	store := agent.NewFileCheckPointStore(dir)

	// 目录还不存在: 空列表, Latest ok=false
	if infos, err := store.List(); err != nil || len(infos) != 0 {
		t.Fatalf("目录不存在应返回空列表, infos=%v err=%v", infos, err)
	}
	if id, ok, err := store.Latest(); err != nil || ok || id != "" {
		t.Fatalf("没有 checkpoint 时 Latest 应 ok=false, 实际 id=%q ok=%v err=%v", id, ok, err)
	}

	ctx := context.Background()
	for _, id := range []string{"ask-1", "ask-2", "deep-1"} {
		if err := store.Set(ctx, id, []byte(id)); err != nil {
			t.Fatal(err)
		}
	}
	// 非 .ckpt 文件(元数据/临时文件/目录)应被忽略
	if err := os.WriteFile(filepath.Join(dir, "ask-1.meta.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "junk.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.ckpt"), 0o700); err != nil {
		t.Fatal(err)
	}

	base := time.Now().Add(-time.Hour)
	times := map[string]time.Time{
		"ask-1":  base,
		"deep-1": base.Add(time.Minute),
		"ask-2":  base.Add(2 * time.Minute),
	}
	for id, tm := range times {
		if err := os.Chtimes(filepath.Join(dir, id+".ckpt"), tm, tm); err != nil {
			t.Fatal(err)
		}
	}

	infos, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 3 {
		t.Fatalf("应只列出 3 个 .ckpt, 实际 %+v", infos)
	}
	wantOrder := []string{"ask-2", "deep-1", "ask-1"}
	for i, want := range wantOrder {
		if infos[i].ID != want {
			t.Errorf("第 %d 个应为 %s(按修改时间从新到旧), 实际 %s", i, want, infos[i].ID)
		}
		if infos[i].Size != int64(len(want)) || infos[i].Path != filepath.Join(dir, want+".ckpt") || infos[i].ModTime.IsZero() {
			t.Errorf("CheckpointInfo 信息不完整: %+v", infos[i])
		}
	}
	if id, ok, err := store.Latest(); err != nil || !ok || id != "ask-2" {
		t.Errorf("Latest 应为 ask-2, 实际 id=%q ok=%v err=%v", id, ok, err)
	}
	if has, err := store.Has("deep-1"); err != nil || !has {
		t.Errorf("Has(deep-1) 应为 true, 实际 %v %v", has, err)
	}
	if has, err := store.Has("nope"); err != nil || has {
		t.Errorf("Has(nope) 应为 false, 实际 %v %v", has, err)
	}
	if _, err := store.Has("../evil"); err == nil {
		t.Error("Has 应拒绝非法 ID")
	}

	if err := store.Delete(ctx, "ask-2"); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := store.Latest(); err != nil || !ok || id != "deep-1" {
		t.Errorf("删除后 Latest 应为 deep-1, 实际 id=%q ok=%v err=%v", id, ok, err)
	}
}
