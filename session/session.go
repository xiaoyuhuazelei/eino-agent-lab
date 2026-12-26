// Package session 把多轮对话持久化为 JSONL 文件, 供 CLI 重启后恢复上下文。
//
// 设计取舍:
//   - 只存 user / assistant 的纯文本, 不存工具调用细节与模型思考过程;
//     对后续轮次的上下文来说, 用户问题 + 最终回答已经足够。
//   - 追加写 + 每条一行 JSON, 崩溃最多丢最后半行(读取时跳过损坏行)。
//   - 文件权限 0600、目录 0700; 会话 ID 做白名单校验防路径穿越。
package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 会话里只保留两种角色: 用户与助手。
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// idPattern 允许中英文/数字开头, 后跟字母数字(含中文)与 . _ -, 最长 64 字符;
// 不允许路径分隔符和开头的符号, 从根上杜绝 ../ 之类的目录穿越。
var idPattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]{0,63}$`)

// Message 是一条持久化的对话消息。
type Message struct {
	Role    string    `json:"role"`
	Content string    `json:"content"`
	Time    time.Time `json:"time"`
}

// Store 对应 <dir>/<id>.jsonl 一个会话文件, 并发安全。
type Store struct {
	mu   sync.Mutex
	id   string
	path string
}

// NewStore 校验会话 ID 并准备会话目录(不存在则创建)。
func NewStore(dir, id string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("会话目录不能为空")
	}
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("会话 ID %q 不合法: 只允许中英文/数字开头, 后跟字母数字与 . _ -, 最长 64 字符", id)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{id: id, path: filepath.Join(dir, id+".jsonl")}, nil
}

// ID 返回会话 ID。
func (s *Store) ID() string { return s.id }

// Path 返回会话文件路径。
func (s *Store) Path() string { return s.path }

// Load 读取全部历史消息; 会话文件不存在时返回空切片;
// 末尾损坏行(如进程崩溃写了一半)或未知角色会被跳过, 不影响前面的有效消息。
func (s *Store) Load() ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var msgs []Message
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		if (m.Role != RoleUser && m.Role != RoleAssistant) || m.Content == "" {
			continue
		}
		msgs = append(msgs, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

// Append 追加消息并落盘(每条一行 JSON, 追加后 fsync)。
func (s *Store) Append(msgs ...Message) error {
	if len(msgs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	now := time.Now()
	for i := range msgs {
		if msgs[i].Time.IsZero() {
			msgs[i].Time = now
		}
		raw, err := json.Marshal(msgs[i])
		if err != nil {
			return err
		}
		if _, err := f.Write(append(raw, '\n')); err != nil {
			return err
		}
	}
	return f.Sync()
}

// Clear 删除会话文件; 文件不存在视为成功。
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// History 按预算从最旧处裁剪历史, 返回给模型的最近若干条消息:
//   - 最多 maxMessages 条; 总字符(rune)不超过 maxChars(至少保留最后一条);
//   - 裁剪后必须从 user 消息开头, 不把孤立的 assistant 回答塞给模型;
//   - maxMessages 与 maxChars 都 <= 0 表示不裁剪。
func History(msgs []Message, maxMessages, maxChars int) []Message {
	if maxMessages <= 0 && maxChars <= 0 {
		return append([]Message(nil), msgs...)
	}
	start := len(msgs)
	count, chars := 0, 0
	for i := len(msgs) - 1; i >= 0; i-- {
		n := len([]rune(msgs[i].Content))
		if maxMessages > 0 && count >= maxMessages {
			break
		}
		if maxChars > 0 && count > 0 && chars+n > maxChars {
			break
		}
		chars += n
		count++
		start = i
	}
	// 向前推到下一轮 user 消息的开头, 丢掉半截轮次
	for start < len(msgs) && msgs[start].Role != RoleUser {
		start++
	}
	if start >= len(msgs) {
		return nil
	}
	return append([]Message(nil), msgs[start:]...)
}
