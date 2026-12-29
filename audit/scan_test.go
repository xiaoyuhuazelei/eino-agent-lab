package audit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

const riskyGo = `package demo

import (
	"context"
	"crypto/tls"
	"net/http"
	"os/exec"
)

func risky(ctx context.Context) {
	http.Get("http://example.com")
	_ = &tls.Config{InsecureSkipVerify: true}
	apiKey := "abcdefghijklmnop1234"
	exec.Command("sh", "-c", "ls")
	panic("boom")
	// TODO: refactor me
}
`

func TestScanRules(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "good.go", "package demo\n\nfunc Add(a, b int) int { return a + b }\n")
	writeTestFile(t, root, "bad.go", riskyGo)
	writeTestFile(t, root, "bad_test.go", "package demo\n\nconst fake = \"sk-lf-abcdefgh12345\"\n\nfunc TestX() { panic(\"test panic\") }\n")
	writeTestFile(t, root, "sub/s.go", "package sub\n\nimport \"net/http\"\n\nfunc s() { http.Get(\"http://x\") }\n")
	writeTestFile(t, root, "notes/n.go", "package notes\n\nimport \"net/http\"\n\nfunc n() { http.Get(\"http://x\") }\n")

	ctx := context.Background()
	res, err := Scan(ctx, root, ".", ScanOptions{RunTools: false})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	// good.go / bad.go / bad_test.go / sub/s.go; notes/ 应被跳过
	if len(res.Files) != 4 {
		t.Fatalf("应扫描 4 个 Go 文件, 实际 %d: %+v", len(res.Files), res.Files)
	}
	if res.Lines <= 0 {
		t.Errorf("行数统计异常: %d", res.Lines)
	}

	got := map[string]bool{}
	for _, h := range res.RuleHits {
		if h.File == "bad_test.go" {
			t.Errorf("_test.go 不应参与规则扫描: %+v", h)
		}
		if h.File == "notes/n.go" {
			t.Errorf("notes/ 应被跳过: %+v", h)
		}
		got[h.Source] = true
		if h.Line <= 0 || h.Title == "" || h.Fix == "" || h.Evidence == "" {
			t.Errorf("命中条目字段不完整: %+v", h)
		}
	}
	for _, want := range []string{
		"规则 hardcoded-secret",
		"规则 insecure-tls",
		"规则 http-default-client",
		"规则 shell-exec",
		"规则 panic-use",
		"规则 todo-comment",
	} {
		if !got[want] {
			t.Errorf("缺少规则命中 %q, 实际: %v", want, got)
		}
	}

	// 限定子目录: 只扫 sub 下的文件
	sub, err := Scan(ctx, root, "sub", ScanOptions{})
	if err != nil {
		t.Fatalf("子目录 Scan 失败: %v", err)
	}
	if len(sub.Files) != 1 || sub.Files[0].Path != "sub/s.go" {
		t.Errorf("子目录文件列表不对: %+v", sub.Files)
	}
	for _, h := range sub.RuleHits {
		if !strings.HasPrefix(h.File, "sub/") {
			t.Errorf("子目录巡检不应包含范围外文件: %+v", h)
		}
	}
}

func TestScanRejectsBadTarget(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package demo\n")
	ctx := context.Background()
	for _, target := range []string{"..", "../outside", "/etc", "a.go"} {
		if _, err := Scan(ctx, root, target, ScanOptions{}); err == nil {
			t.Errorf("target=%q 应返回错误", target)
		}
	}
	if _, err := Scan(ctx, root, "missing", ScanOptions{}); err == nil {
		t.Error("不存在的目录应返回错误")
	}
}

func TestScanRunsGofmt(t *testing.T) {
	if _, err := exec.LookPath("gofmt"); err != nil {
		t.Skip("环境里没有 gofmt, 跳过")
	}
	root := t.TempDir()
	writeTestFile(t, root, "ugly.go", "package demo\nimport \"fmt\"\nfunc f( ){fmt.Println( \"x\" )}\n")
	writeTestFile(t, root, "ok.go", "package demo\n\n// Fine 已经格式化。\nfunc Fine() {}\n")

	res, err := Scan(context.Background(), root, ".", ScanOptions{RunTools: true})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if len(res.FormatFiles) != 1 || res.FormatFiles[0] != "ugly.go" {
		t.Errorf("gofmt 应只列出 ugly.go, 实际 %v (warnings=%v)", res.FormatFiles, res.Warnings)
	}
}

func TestParseVetOutput(t *testing.T) {
	out := "# einoagent/agent\n" +
		"agent\\agent.go:42:13: fmt.Printf call has arguments but no formatting directives\n" +
		"obs/trace.go:12: unreachable code\n" +
		"vet: something odd\n"
	findings, notes := parseVetOutput(out)
	if len(findings) != 2 {
		t.Fatalf("应解析出 2 条 vet 问题, 实际 %d: %+v", len(findings), findings)
	}
	first := findings[0]
	if first.File != "agent/agent.go" || first.Line != 42 || first.Severity != SevP1 || first.Source != "go vet" {
		t.Errorf("第一条解析不对: %+v", first)
	}
	if !strings.Contains(first.Title, "fmt.Printf") {
		t.Errorf("标题应包含 vet 消息: %q", first.Title)
	}
	if findings[1].File != "obs/trace.go" || findings[1].Line != 12 {
		t.Errorf("第二条解析不对: %+v", findings[1])
	}
	joined := strings.Join(notes, "|")
	if !strings.Contains(joined, "# einoagent/agent") || !strings.Contains(joined, "vet: something odd") {
		t.Errorf("非文件行应进入 notes: %v", notes)
	}

	if f, n := parseVetOutput("  \n"); f != nil || n != nil {
		t.Errorf("空输出应返回 nil, 实际 %v %v", f, n)
	}
}
