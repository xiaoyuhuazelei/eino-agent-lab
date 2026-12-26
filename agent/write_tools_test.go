package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
)

func TestWriteFileTool(t *testing.T) {
	root := t.TempDir()
	fs := FileTools{Root: root}
	wt := NewWriteFileTool(fs)
	ctx := context.Background()

	out, err := wt.InvokableRun(ctx, `{"path":"notes/demo.md","content":"第一版"}`)
	if err != nil || !strings.Contains(out, "已新建 notes/demo.md") {
		t.Fatalf("新建文件失败: out=%q err=%v", out, err)
	}
	body, err := os.ReadFile(filepath.Join(root, "notes", "demo.md"))
	if err != nil || string(body) != "第一版" {
		t.Fatalf("文件内容不对: %q err=%v", body, err)
	}

	out, err = wt.InvokableRun(ctx, `{"path":"notes/demo.md","content":"第二版"}`)
	if err != nil || !strings.Contains(out, "已覆盖 notes/demo.md") {
		t.Fatalf("覆盖文件失败: out=%q err=%v", out, err)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "notes", "demo.md")); string(body) != "第二版" {
		t.Errorf("覆盖后内容不对: %q", body)
	}

	// 敏感路径、越界路径、目录、超限内容都应报错
	bad := []string{
		`{"path":".env","content":"x"}`,
		`{"path":"sub/.env.local","content":"x"}`,
		`{"path":"../escape.txt","content":"x"}`,
		`{"path":".git/config","content":"x"}`,
		`{"path":"notes/","content":"x"}`,
		`{"path":"notes","content":"x"}`,
		`{"path":"big.txt","content":"` + strings.Repeat("a", maxWriteBytes+1) + `"}`,
	}
	for _, args := range bad {
		if _, err := wt.InvokableRun(ctx, args); err == nil {
			t.Errorf("应拒绝写入参数: %.80s", args)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "..", "escape.txt")); err == nil {
		t.Error("越界文件被写到了工作目录外")
	}
}

func TestNoteSlug(t *testing.T) {
	cases := map[string]string{
		"我的第一篇笔记":               "我的第一篇笔记",
		"hello world!":          "hello-world",
		"../../etc/passwd":      "etc-passwd",
		"a/b\\c:d*e?f":          "a-b-c-d-e-f",
		"   ":                   "untitled",
		"!!!":                   "untitled",
		strings.Repeat("长", 30): strings.Repeat("长", 24),
	}
	for in, want := range cases {
		if got := noteSlug(in); got != want {
			t.Errorf("noteSlug(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestPublishNoteTool(t *testing.T) {
	root := t.TempDir()
	pt := NewPublishNoteTool(FileTools{Root: root})
	ctx := context.Background()

	out, err := pt.InvokableRun(ctx, `{"title":"HITL 入门/笔记","content":"正文 **markdown**"}`)
	if err != nil || !strings.Contains(out, "已发布笔记") || !strings.Contains(out, "notes/HITL-入门-笔记.md") {
		t.Fatalf("发布笔记失败: out=%q err=%v", out, err)
	}
	body, err := os.ReadFile(filepath.Join(root, "notes", "HITL-入门-笔记.md"))
	if err != nil {
		t.Fatalf("笔记文件未生成: %v", err)
	}
	if !strings.Contains(string(body), "# HITL 入门/笔记") || !strings.Contains(string(body), "正文 **markdown**") || !strings.Contains(string(body), "发布时间") {
		t.Errorf("笔记内容不完整: %q", body)
	}
	logBody, err := os.ReadFile(filepath.Join(root, "notes", "published.log"))
	if err != nil || !strings.Contains(string(logBody), "HITL 入门/笔记") || !strings.Contains(string(logBody), "notes/HITL-入门-笔记.md") {
		t.Errorf("发布日志不对: %q err=%v", logBody, err)
	}

	// 标题注入路径字符时, 仍必须落在 notes/ 内
	if _, err := pt.InvokableRun(ctx, `{"title":"../../evil","content":"x"}`); err != nil {
		t.Fatalf("恶意标题不应报错而是被清洗: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "..", "evil.md")); err == nil {
		t.Error("恶意标题把文件写到工作目录外了")
	}
	if _, err := os.Stat(filepath.Join(root, "evil.md")); err == nil {
		t.Error("恶意标题不应写到项目根目录")
	}
	if _, err := pt.InvokableRun(ctx, `{"title":"  ","content":"x"}`); err == nil {
		t.Error("空标题应报错")
	}
}

// TestRecoverToolErrorPassesInterrupt 确保错误恢复中间件不会把中断信号吞成工具报错。
func TestRecoverToolErrorPassesInterrupt(t *testing.T) {
	interruptErr := tool.Interrupt(context.Background(), "need approval")
	if interruptErr == nil {
		t.Fatal("tool.Interrupt 应返回中断信号")
	}
	mw := RecoverToolError()
	wrapped := mw.Invokable(func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
		return nil, interruptErr
	})
	out, err := wrapped(context.Background(), &compose.ToolInput{Name: "write_file"})
	if err == nil {
		t.Fatalf("中断信号不应被吞掉, out=%+v", out)
	}
	if _, ok := compose.IsInterruptRerunError(err); !ok {
		t.Fatalf("应原样上抛中断信号, 实际 err=%T %v", err, err)
	}
}
