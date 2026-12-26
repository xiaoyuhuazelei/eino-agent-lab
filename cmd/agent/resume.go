package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"einoagent/agent"
)

// pendingMeta 是 checkpoint 的旁路元数据: 记录被取消/中断的那轮问题、模式与会话。
// --resume 用它恢复原问题展示, 并在续跑成功后把这一轮问答写回原会话。
type pendingMeta struct {
	CheckpointID string    `json:"checkpoint_id"`
	Question     string    `json:"question"`
	Mode         string    `json:"mode,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

var checkpointIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func pendingMetaPath(dir, cpID string) (string, error) {
	if !checkpointIDPattern.MatchString(cpID) {
		return "", fmt.Errorf("非法 checkpoint ID %q", cpID)
	}
	return filepath.Join(dir, cpID+".meta.json"), nil
}

// savePendingMeta 原子写入元数据(0600), 目录不存在时创建。
func savePendingMeta(dir string, meta pendingMeta) error {
	p, err := pendingMetaPath(dir, meta.CheckpointID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// loadPendingMeta 读取元数据; 文件不存在返回 (nil, nil)。
func loadPendingMeta(dir, cpID string) (*pendingMeta, error) {
	p, err := pendingMetaPath(dir, cpID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m pendingMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("元数据损坏: %w", err)
	}
	return &m, nil
}

func deletePendingMeta(dir, cpID string) error {
	p, err := pendingMetaPath(dir, cpID)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// resolveResumeID 决定要恢复的 checkpoint ID: 指定 ID 必须存在; 未指定取最近一个,
// 有多个时列出候选(默认仍取最近, 可用 --resume <id> 精确指定)。
func resolveResumeID(store *agent.FileCheckPointStore, want string) (string, error) {
	if want != "" {
		has, err := store.Has(want)
		if err != nil {
			return "", err
		}
		if !has {
			return "", fmt.Errorf("找不到 checkpoint %q (目录 %s)", want, store.Dir)
		}
		return want, nil
	}
	infos, err := store.List()
	if err != nil {
		return "", err
	}
	if len(infos) == 0 {
		return "", fmt.Errorf("没有可恢复的 checkpoint (目录 %s); 被 Ctrl+C 取消或中断的问答会自动保留现场", store.Dir)
	}
	if len(infos) > 1 {
		fmt.Printf("[恢复] 发现 %d 个 checkpoint, 默认取最近一个; 也可用 --resume <id> 指定:\n", len(infos))
		for i, info := range infos {
			if i >= 5 {
				fmt.Printf("       … 其余 %d 个略\n", len(infos)-5)
				break
			}
			fmt.Printf("       %s  (%s, %d 字节)\n", info.ID, info.ModTime.Local().Format("2006-01-02 15:04:05"), info.Size)
		}
	}
	return infos[0].ID, nil
}

// checkpointExists 判断 checkpoint 是否还在(用于清理孤立的元数据文件)。
func checkpointExists(store interface {
	Get(context.Context, string) ([]byte, bool, error)
}, cpID string) bool {
	_, ok, err := store.Get(context.Background(), cpID)
	return err == nil && ok
}
