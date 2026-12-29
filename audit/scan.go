// Package audit 实现代码巡检: 确定性预检(gofmt / go vet / 内置规则) + 模型复核 + 整改清单渲染。
package audit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// GoFile 是巡检范围内的一个 Go 文件(路径相对工作区根)。
type GoFile struct {
	Path  string
	Lines int
}

// ScanResult 是确定性预检的结果(不调用模型)。
type ScanResult struct {
	Target      string    // 巡检范围(相对工作区根), "." 表示整个工作区
	Files       []GoFile  // 范围内的 Go 文件
	Lines       int       // 范围内容 Go 文件总行数
	FormatFiles []string  // gofmt -l 未格式化的文件
	VetOutput   string    // go vet 原始输出(已截断)
	RuleHits    []Finding // 内置规则命中
	Warnings    []string  // 工具不可用等非致命问题
}

// ScanOptions 控制确定性预检的行为。
type ScanOptions struct {
	// RunTools 是否调用外部 gofmt / go vet; 单测只测内置规则时可设为 false。
	RunTools bool
}

const (
	maxScanFileBytes = 512 * 1024 // 内置规则最多扫描 512 KB 的单个 Go 文件
	maxVetOutput     = 4000       // go vet 输出最多保留 4000 字符
)

// rule 是一条确定性静态规则: 命中即产生一条 Finding, 避免把明显的危险写法交给模型碰运气。
type rule struct {
	ID       string
	Severity string
	Category string
	Title    string
	Fix      string
	Pattern  *regexp.Regexp
}

var rules = []rule{
	{
		ID: "hardcoded-secret", Severity: SevP0, Category: "security",
		Title: "疑似硬编码密钥或口令",
		Fix:   "改为从环境变量或密钥管理服务读取; 已提交的真实密钥应立即轮换, 不要写入仓库与文档",
		// 形如 apiKey := "xxxx" / secret: "xxxx" 的赋值, 或直接的 oc_sk_/sk-/pk-lf- 密钥字面量
		Pattern: regexp.MustCompile(`(?i)((api[_-]?key|apikey|secret|passwd|password|access[_-]?token)\s*(:=|:|=)\s*"[^"\s]{12,}"|"(oc_sk_|sk-|pk-lf-|sk-lf-)[A-Za-z0-9_-]{8,}")`),
	},
	{
		ID: "insecure-tls", Severity: SevP0, Category: "security",
		Title:   "TLS 跳过证书校验",
		Fix:     "去掉 InsecureSkipVerify; 自签场景改用自定义 CA 池做校验",
		Pattern: regexp.MustCompile(`InsecureSkipVerify\s*:\s*true`),
	},
	{
		ID: "http-default-client", Severity: SevP1, Category: "bug",
		Title:   "使用默认 HTTP 客户端, 没有超时控制",
		Fix:     "使用带 Timeout 的 http.Client, 并给请求设置 context 截止时间",
		Pattern: regexp.MustCompile(`\bhttp\.(Get|Post|Head|PostForm)\(`),
	},
	{
		ID: "shell-exec", Severity: SevP1, Category: "security",
		Title:   "通过 shell 执行外部命令, 有命令注入风险",
		Fix:     "改用 exec.Command 的可执行文件 + 参数列表形式, 不要把用户输入拼进 shell 字符串",
		Pattern: regexp.MustCompile(`(?i)exec\.Command(Context)?\(.*(sh|bash|cmd|powershell)["']?\s*,\s*["']?(-c|/c|-command)`),
	},
	{
		ID: "panic-use", Severity: SevP2, Category: "style",
		Title:   "使用 panic, 需确认是否应该返回 error",
		Fix:     "库代码用 error 返回可预期失败; 仅入口/初始化不可恢复错误才 panic 并写清原因",
		Pattern: regexp.MustCompile(`^\s*panic\(`),
	},
	{
		ID: "todo-comment", Severity: SevP2, Category: "style",
		Title: "遗留 TODO/FIXME 注释",
		Fix:   "补上 issue 编号或处理时限, 能处理就尽快处理",
		// 用 \b 限定整词, 避免把 write_todos 之类的标识符或 "xxxx" 误判成待办标记;
		// 正则本身拆成两行拼接, 防止扫描本文件时把规则定义那一行也当成命中。
		Pattern: regexp.MustCompile(
			`(?i)(//|/\*)` +
				`.*\b(TODO|FIXME|XXX)\b`,
		),
	},
}

// Scan 对 root 下的 target 子目录做确定性预检(只读, 不调用模型)。
// target 必须是工作区內的相对目录, 空字符串或 "." 表示整个工作区。
func Scan(ctx context.Context, root, target string, opt ScanOptions) (*ScanResult, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	target = strings.TrimSpace(strings.ReplaceAll(target, "\\", "/"))
	if target == "" {
		target = "."
	}
	target = filepath.ToSlash(filepath.Clean(target))
	if filepath.IsAbs(target) || target == ".." || strings.HasPrefix(target, "../") {
		return nil, fmt.Errorf("巡检范围必须是工作区内的相对路径, 实际为 %q", target)
	}
	absTarget := filepath.Join(absRoot, filepath.FromSlash(target))
	st, err := os.Stat(absTarget)
	if err != nil {
		return nil, fmt.Errorf("巡检范围不可用: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("巡检范围必须是目录: %q", target)
	}

	res := &ScanResult{Target: target}
	walkErr := filepath.WalkDir(absTarget, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == absTarget {
				return err
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("跳过不可读路径 %s: %v", path, err))
			return nil
		}
		if d.IsDir() {
			if path != absTarget && skipWalkDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(strings.ToLower(d.Name()), ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(absRoot, path)
		if relErr != nil {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("读取 %s 失败: %v", filepath.ToSlash(rel), readErr))
			return nil
		}
		res.Files = append(res.Files, GoFile{Path: filepath.ToSlash(rel), Lines: countLines(data)})
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Slice(res.Files, func(i, j int) bool { return res.Files[i].Path < res.Files[j].Path })
	for _, f := range res.Files {
		res.Lines += f.Lines
	}

	if opt.RunTools && len(res.Files) > 0 {
		res.FormatFiles, res.Warnings = runGofmt(ctx, absRoot, res.Files, res.Warnings)
		var vetWarn string
		res.VetOutput, vetWarn = runGoVet(ctx, absRoot, target)
		if vetWarn != "" {
			res.Warnings = append(res.Warnings, vetWarn)
		}
	}
	res.RuleHits = scanRules(absRoot, res.Files)
	return res, nil
}

// skipWalkDir 跳过隐藏目录与常见非源码/运行时目录。
func skipWalkDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "vendor", "node_modules", "traces", "sessions", "notes", "testdata":
		return true
	}
	return false
}

func countLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte("\n"))
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// runGofmt 只检查本次收集到的文件, 避免把被跳过的目录(notes/traces 等)也报出来。
func runGofmt(ctx context.Context, absRoot string, files []GoFile, warnings []string) ([]string, []string) {
	args := make([]string, 0, len(files)+1)
	args = append(args, "-l")
	for _, f := range files {
		args = append(args, f.Path)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "gofmt", args...)
	cmd.Dir = absRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	var formatted []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		p = strings.TrimPrefix(filepath.ToSlash(p), "./")
		formatted = append(formatted, p)
	}
	sort.Strings(formatted)
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		warnings = append(warnings, "gofmt 执行异常: "+shorten(msg, 300))
	}
	return formatted, warnings
}

// runGoVet 对目标范围运行 go vet; 有输出不代表执行失败(通常就是发现问题)。
func runGoVet(ctx context.Context, absRoot, target string) (string, string) {
	pattern := "./..."
	if target != "." {
		pattern = "./" + target + "/..."
	}
	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "go", "vet", pattern)
	cmd.Dir = absRoot
	out, runErr := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if len(text) > maxVetOutput {
		text = shorten(text, maxVetOutput) + "\n…(输出已截断)"
	}
	switch {
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return text, "go vet 超时(120s), 已跳过"
	case runErr != nil && text == "":
		return "", "go vet 执行失败: " + runErr.Error()
	}
	return text, ""
}

// scanRules 按内置规则扫描非测试 Go 文件(测试里的假密钥/构造数据容易误报, 交给模型判断)。
func scanRules(absRoot string, files []GoFile) []Finding {
	var hits []Finding
	for _, f := range files {
		if strings.HasSuffix(f.Path, "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(f.Path)))
		if err != nil || len(data) > maxScanFileBytes {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		for i, line := range lines {
			for _, r := range rules {
				if !r.Pattern.MatchString(line) {
					continue
				}
				hits = append(hits, Finding{
					Severity: r.Severity,
					Category: r.Category,
					File:     f.Path,
					Line:     i + 1,
					Title:    r.Title,
					Evidence: shorten(strings.TrimSpace(line), 160),
					Fix:      r.Fix,
					Source:   "规则 " + r.ID,
				})
				break // 同一行只记一条规则, 避免重复告警
			}
		}
	}
	return hits
}
