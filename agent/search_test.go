package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchCodeTool(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package demo\n\nfunc Foo() int {\n\treturn 1\n}\n")
	write("sub/b.go", "package sub\n\n// Foo doc\nfunc Foo() {}\n")
	write("notes/skip.go", "package notes\n// Foo inside notes\n")
	write(".env", "KEY=Foo\n")
	write("bin.dat", "Foo\x00binary\n")

	tool := NewSearchCodeTool(FileTools{Root: root})
	ctx := context.Background()

	out, err := tool.InvokableRun(ctx, `{"pattern":"Foo","dir":"."}`)
	if err != nil {
		t.Fatalf("搜索失败: %v", err)
	}
	for _, want := range []string{"a.go:3: func Foo() int {", "sub/b.go:4: func Foo() {}"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"skip.go", ".env", "bin.dat", "KEY=Foo"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("输出不应包含 %q:\n%s", unwanted, out)
		}
	}

	// 限定子目录
	subOut, err := tool.InvokableRun(ctx, `{"pattern":"Foo","dir":"sub"}`)
	if err != nil {
		t.Fatalf("子目录搜索失败: %v", err)
	}
	if !strings.Contains(subOut, "sub/b.go:4:") || strings.Contains(subOut, "a.go:") {
		t.Errorf("子目录搜索结果不符合预期: %s", subOut)
	}

	// 无匹配
	none, err := tool.InvokableRun(ctx, `{"pattern":"DoesNotExist","dir":"."}`)
	if err != nil || none != "(无匹配)" {
		t.Errorf("无匹配时返回 %q err=%v", none, err)
	}

	// 非法正则 / 空 pattern / 目录越界 / 敏感目录 / 目标是文件
	bad := []struct {
		args string
		want string
	}{
		{`{"pattern":"("}`, "正则"},
		{`{"pattern":"  "}`, "pattern 不能为空"},
		{`{"pattern":"Foo","dir":"../"}`, "工作目录之外"},
		{`{"pattern":"Foo","dir":".env"}`, "敏感"},
		{`{"pattern":"Foo","dir":"a.go"}`, "dir 必须是目录"},
	}
	for _, tc := range bad {
		if _, err := tool.InvokableRun(ctx, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s 应报错含 %q, 实际 err=%v", tc.args, tc.want, err)
		}
	}
}
