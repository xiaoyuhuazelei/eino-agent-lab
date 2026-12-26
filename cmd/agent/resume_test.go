package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"einoagent/agent"
)

func TestPendingMetaRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "checkpoints")
	cpID := "ask-20261226-101010.000"
	meta := pendingMeta{
		CheckpointID: cpID,
		Question:     "写一篇笔记",
		Mode:         "deep",
		SessionID:    "demo",
		CreatedAt:    time.Now().Truncate(time.Second),
	}
	if err := savePendingMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	p, err := pendingMetaPath(dir, cpID)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 && runtime.GOOS != "windows" {
		// Windows 上 Go 不保留 Unix 权限位(显示为 0666), 只在类 Unix 系统断言 0600
		t.Errorf("元数据文件权限应为 0600, 实际 %v", fi.Mode().Perm())
	}
	got, err := loadPendingMeta(dir, cpID)
	if err != nil || got == nil {
		t.Fatalf("读取元数据失败: got=%v err=%v", got, err)
	}
	if got.CheckpointID != cpID || got.Question != meta.Question || got.Mode != meta.Mode ||
		got.SessionID != meta.SessionID || !got.CreatedAt.Equal(meta.CreatedAt) {
		t.Errorf("元数据内容不一致: got=%+v want=%+v", *got, meta)
	}

	if err := deletePendingMeta(dir, cpID); err != nil {
		t.Fatal(err)
	}
	if err := deletePendingMeta(dir, cpID); err != nil {
		t.Errorf("重复删除应视为成功: %v", err)
	}
	if got, err := loadPendingMeta(dir, cpID); err != nil || got != nil {
		t.Errorf("元数据不存在应返回 (nil, nil), 实际 got=%v err=%v", got, err)
	}

	if _, err := pendingMetaPath(dir, "../escape"); err == nil {
		t.Error("非法 checkpoint ID 应报错")
	}
	if err := savePendingMeta(dir, pendingMeta{CheckpointID: "a/b"}); err == nil {
		t.Error("保存非法 checkpoint ID 应报错")
	}

	// 损坏的元数据文件要报错, 让调用方回退到「无元数据直接续跑」而不是死循环
	badPath, err := pendingMetaPath(dir, "ask-broken")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPendingMeta(dir, "ask-broken"); err == nil {
		t.Error("损坏的元数据应报错")
	}
}

func TestResolveResumeID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "checkpoints")
	store := agent.NewFileCheckPointStore(dir)

	if _, err := resolveResumeID(store, ""); err == nil || !strings.Contains(err.Error(), "没有可恢复的 checkpoint") {
		t.Fatalf("空目录应提示没有可恢复的 checkpoint, 实际 err=%v", err)
	}
	if _, err := resolveResumeID(store, "ask-404"); err == nil || !strings.Contains(err.Error(), "找不到 checkpoint") {
		t.Fatalf("不存在的 ID 应报错, 实际 err=%v", err)
	}

	ctx := context.Background()
	for _, id := range []string{"ask-1", "ask-2", "deep-1"} {
		if err := store.Set(ctx, id, []byte("ckpt")); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(-time.Hour)
	for id, tm := range map[string]time.Time{
		"ask-1":  base,
		"deep-1": base.Add(time.Minute),
		"ask-2":  base.Add(2 * time.Minute),
	} {
		if err := os.Chtimes(filepath.Join(dir, id+".ckpt"), tm, tm); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := resolveResumeID(store, ""); err != nil || got != "ask-2" {
		t.Errorf("不指定 ID 应取最近一个 ask-2, 实际 %q err=%v", got, err)
	}
	if got, err := resolveResumeID(store, "ask-1"); err != nil || got != "ask-1" {
		t.Errorf("指定已存在的 ID 应原样返回, 实际 %q err=%v", got, err)
	}
	if _, err := resolveResumeID(store, "ask-404"); err == nil || !strings.Contains(err.Error(), "找不到 checkpoint") {
		t.Errorf("指定不存在 ID 应报错, 实际 %v", err)
	}
	if _, err := resolveResumeID(store, "../evil"); err == nil {
		t.Error("非法 ID 应报错")
	}
}

func TestCheckpointExists(t *testing.T) {
	store := agent.NewFileCheckPointStore(filepath.Join(t.TempDir(), "checkpoints"))
	ctx := context.Background()
	if checkpointExists(store, "ask-1") {
		t.Error("未写入前应为 false")
	}
	if err := store.Set(ctx, "ask-1", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if !checkpointExists(store, "ask-1") {
		t.Error("写入后应为 true")
	}
	if err := store.Delete(ctx, "ask-1"); err != nil {
		t.Fatal(err)
	}
	if checkpointExists(store, "ask-1") {
		t.Error("删除后应为 false")
	}
}
