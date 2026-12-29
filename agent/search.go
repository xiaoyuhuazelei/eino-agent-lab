package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

const (
	maxSearchFileBytes = 256 * 1024 // 单个文件最多扫描 256 KB, 避免把大文件/二进制读进内存
	maxSearchMatches   = 60         // 单次搜索最多返回 60 条命中
	maxSearchFiles     = 400        // 单次搜索最多遍历 400 个文件
	maxSearchLineRunes = 220        // 单条命中展示时截断的超长行字符数
)

type searchInput struct {
	Pattern string `json:"pattern"`
	Dir     string `json:"dir"`
}

// NewSearchCodeTool 返回按正则搜索文本文件的只读工具。
// 它复用 FileTools.safePath 的路径边界与敏感目录防护, 跳过 .git/.env/traces/sessions 等目录,
// 输出「相对路径:行号: 内容」, 供代码巡检/排查时先定位再精读(模型不用凭猜测逐个读整文件)。
func NewSearchCodeTool(ft FileTools) tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "search_code",
			Desc: "在工作目录内按 Go 正则表达式搜索文本文件, 返回 路径:行号: 内容 (最多 60 条); 用于定位函数、错误处理、敏感调用等",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"pattern": {Type: schema.String, Desc: "Go 正则表达式, 例如 func NewRunner 或 http\\.Get", Required: true},
				"dir":     {Type: schema.String, Desc: "相对目录路径, 根目录用 .(省略时用根目录)"},
			}),
		},
		func(_ context.Context, in searchInput) (string, error) {
			if strings.TrimSpace(in.Pattern) == "" {
				return "", errors.New("pattern 不能为空")
			}
			re, err := regexp.Compile(in.Pattern)
			if err != nil {
				return "", fmt.Errorf("pattern 不是合法正则: %w", err)
			}
			dir := strings.TrimSpace(in.Dir)
			if dir == "" {
				dir = "."
			}
			start, err := ft.safePath(dir)
			if err != nil {
				return "", err
			}
			st, err := os.Stat(start)
			if err != nil {
				return "", err
			}
			if !st.IsDir() {
				return "", errors.New("dir 必须是目录; 读单个文件请用 read_file")
			}
			absRoot, err := filepath.Abs(ft.Root)
			if err != nil {
				return "", err
			}

			var out []string
			scanned := 0
			truncated := false
			walkErr := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					if path == start {
						return err
					}
					return nil // 单个子项不可读不影响整次搜索
				}
				if d.IsDir() {
					if path != start && shouldSkipSearchDir(d.Name()) {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					return nil
				}
				// 文件级也要拦敏感文件: .env/.env.local 等是文件而不是目录, 只拦目录会漏掉密钥文件
				if isSensitiveName(d.Name()) {
					return nil
				}
				if scanned >= maxSearchFiles {
					truncated = true
					return fs.SkipAll
				}
				scanned++
				info, err := d.Info()
				if err != nil || info.Size() > maxSearchFileBytes {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil || isBinaryData(data) {
					return nil
				}
				rel, err := filepath.Rel(absRoot, path)
				if err != nil {
					return nil
				}
				relSlash := filepath.ToSlash(rel)
				lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
				for i, line := range lines {
					if !re.MatchString(line) {
						continue
					}
					out = append(out, fmt.Sprintf("%s:%d: %s", relSlash, i+1, truncateRunes(strings.TrimSpace(line), maxSearchLineRunes)))
					if len(out) >= maxSearchMatches {
						truncated = true
						return fs.SkipAll
					}
				}
				return nil
			})
			if walkErr != nil {
				return "", walkErr
			}
			if len(out) == 0 {
				return "(无匹配)", nil
			}
			if truncated {
				out = append(out, fmt.Sprintf("(结果已截断: 最多返回 %d 条, 可缩小 dir 或细化 pattern)", maxSearchMatches))
			}
			return strings.Join(out, "\n"), nil
		},
	)
}

// shouldSkipSearchDir 跳过运行时产物与敏感目录, 避免搜索结果被无关文件淹没。
func shouldSkipSearchDir(name string) bool {
	if isSensitiveName(name) {
		return true
	}
	switch strings.ToLower(name) {
	case "traces", "sessions", "notes", "testdata", "vendor", "node_modules":
		return true
	}
	return false
}

// isBinaryData 通过前 512 字节是否含 NUL 判断二进制文件, 避免把可执行文件/图片当文本扫描。
func isBinaryData(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for _, b := range data[:n] {
		if b == 0 {
			return true
		}
	}
	return false
}

// truncateRunes 按字符(而非字节)截断, 避免截断中文出现乱码。
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
