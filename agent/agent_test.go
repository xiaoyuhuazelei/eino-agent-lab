package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/compose"
)

func TestCalculatorTool(t *testing.T) {
	ctx := context.Background()
	tl := NewCalculatorTool()
	got, err := tl.InvokableRun(ctx, `{"a":123,"b":456,"op":"*"}`)
	if err != nil || got != "56088" {
		t.Fatalf("期望 56088, 实际 %q, err=%v", got, err)
	}
	if _, err := tl.InvokableRun(ctx, `{"a":1,"b":0,"op":"/"}`); err == nil {
		t.Error("除以 0 应返回错误")
	}
	if _, err := tl.InvokableRun(ctx, `{"a":1,"b":2,"op":"%"}`); err == nil {
		t.Error("不支持的运算符应返回错误")
	}
}

func TestNowTool(t *testing.T) {
	got, err := NewNowTool().InvokableRun(context.Background(), `{}`)
	if err != nil || len(got) < 10 {
		t.Fatalf("now 输出异常: %q err=%v", got, err)
	}
}

func TestFileToolsBoundary(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "hello.txt"), "line1\nline2\n")
	mustWrite(t, filepath.Join(root, ".env"), "SECRET=should-not-leak\n")
	mustWrite(t, filepath.Join(root, "sub", "a.txt"), "x\n")
	if err := os.MkdirAll(filepath.Join(root, ".agent"), 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".agent", "history.jsonl"), "{}\n")

	fs := FileTools{Root: root}
	reader := NewReadFileTool(fs)
	lister := NewListFilesTool(fs)
	ctx := context.Background()

	out, err := reader.InvokableRun(ctx, `{"path":"hello.txt"}`)
	if err != nil || !strings.Contains(out, "1 | line1") {
		t.Fatalf("读取文件异常: %q err=%v", out, err)
	}

	// 敏感文件与越界路径必须被拒绝
	denied := []string{
		`{"path":".env"}`,
		`{"path":"../outside.txt"}`,
		`{"path":"sub/../../etc/passwd"}`,
		`{"path":".agent/history.jsonl"}`,
		`{"path":"` + strings.ReplaceAll(filepath.Join(root, "hello.txt"), `\`, `\\`) + `"}`,
	}
	for _, arg := range denied {
		if _, err := reader.InvokableRun(ctx, arg); err == nil {
			t.Errorf("应拒绝路径 %s", arg)
		}
	}

	list, err := lister.InvokableRun(ctx, `{"dir":"."}`)
	if err != nil || !strings.Contains(list, "hello.txt") || strings.Contains(list, ".env") || strings.Contains(list, ".agent") {
		t.Fatalf("列目录结果不对: %q err=%v", list, err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverToolErrorMiddleware(t *testing.T) {
	mw := RecoverToolError()
	failing := func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
		return nil, errors.New("禁止访问敏感文件或目录")
	}
	wrapped := mw.Invokable(failing)
	out, err := wrapped(context.Background(), &compose.ToolInput{Name: "read_file", Arguments: `{"path":".env"}`})
	if err != nil {
		t.Fatalf("中间件应吞掉错误, 实际返回 err=%v", err)
	}
	if !strings.Contains(out.Result, "工具报错") || !strings.Contains(out.Result, "禁止访问") {
		t.Fatalf("应转成可读 observation, 实际 %q", out.Result)
	}
	ok := func(ctx context.Context, in *compose.ToolInput) (*compose.ToolOutput, error) {
		return &compose.ToolOutput{Result: "56088"}, nil
	}
	if out, err := mw.Invokable(ok)(context.Background(), &compose.ToolInput{}); err != nil || out.Result != "56088" {
		t.Fatalf("正常结果不应被改写: %v %v", out, err)
	}
}
