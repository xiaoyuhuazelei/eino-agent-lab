package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/cloudwego/eino/adk"

	"einoagent/config"
)

// FileCheckPointStore 把 Eino 的 HITL checkpoint 落盘: 一个 checkpointID 对应一个 .ckpt 文件。
// 进程内「中断 -> 审批 -> 恢复」直接读写它; 文件保留也方便查看工具中断时的现场。
type FileCheckPointStore struct {
	Dir string
}

// NewFileCheckPointStore 在指定目录创建基于文件的 checkpoint 存储。
func NewFileCheckPointStore(dir string) *FileCheckPointStore {
	return &FileCheckPointStore{Dir: dir}
}

// CheckPointStoreFor 返回配置对应的工作区 checkpoint 存储: <root>/traces/checkpoints。
func CheckPointStoreFor(cfg config.Config) *FileCheckPointStore {
	return NewFileCheckPointStore(filepath.Join(cfg.Root, "traces", "checkpoints"))
}

// checkpointID 只允许安全字符, 防止通过 ID 穿越目录。
var checkpointIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (s *FileCheckPointStore) path(id string) (string, error) {
	if !checkpointIDPattern.MatchString(id) {
		return "", fmt.Errorf("非法 checkpoint ID %q (只允许字母、数字与 . _ -)", id)
	}
	return filepath.Join(s.Dir, id+".ckpt"), nil
}

// Get 读取 checkpoint; 不存在时返回 (nil, false, nil)。
func (s *FileCheckPointStore) Get(_ context.Context, id string) ([]byte, bool, error) {
	p, err := s.path(id)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// Set 原子写入 checkpoint: 先写临时文件再改名, 避免半截文件。
func (s *FileCheckPointStore) Set(_ context.Context, id string, checkpoint []byte) error {
	p, err := s.path(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, checkpoint, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Delete 删除 checkpoint; 不存在视为成功。实现 adk.CheckPointDeleter。
func (s *FileCheckPointStore) Delete(_ context.Context, id string) error {
	p, err := s.path(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

var (
	_ adk.CheckPointStore   = (*FileCheckPointStore)(nil)
	_ adk.CheckPointDeleter = (*FileCheckPointStore)(nil)
)
