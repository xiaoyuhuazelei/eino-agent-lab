package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

// 写类工具的内容上限, 防止一次审批/写入过大内容撑爆上下文或磁盘。
const maxWriteBytes = 64 * 1024

type writeFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// NewWriteFileTool 返回写文件工具(新建或覆盖工作区内的文本文件)。
// 该工具带副作用, 必须配合 RequireApproval 中间件使用, 不要直接挂到无审批的 Agent。
func NewWriteFileTool(fs FileTools) tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "write_file",
			Desc: "在工作目录内新建或覆盖文本文件; 有副作用, 每次调用都会暂停等待用户审批; 覆盖前不备份",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path":    {Type: schema.String, Desc: "工作目录内的相对文件路径, 如 notes/summary.md", Required: true},
				"content": {Type: schema.String, Desc: "要写入的完整文本内容", Required: true},
			}),
		},
		func(_ context.Context, in writeFileInput) (string, error) {
			if len(in.Content) > maxWriteBytes {
				return "", fmt.Errorf("内容 %d 字节超过上限 %d 字节", len(in.Content), maxWriteBytes)
			}
			if strings.HasSuffix(filepath.ToSlash(in.Path), "/") {
				return "", errors.New("path 必须是文件路径, 不能以 / 结尾")
			}
			full, err := fs.safePath(in.Path)
			if err != nil {
				return "", err
			}
			existed := false
			if st, err := os.Stat(full); err == nil {
				if st.IsDir() {
					return "", errors.New("目标是目录, 不能当文件写")
				}
				existed = true
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return "", err
			}
			if err := os.WriteFile(full, []byte(in.Content), 0o600); err != nil {
				return "", err
			}
			action := "新建"
			if existed {
				action = "覆盖"
			}
			return fmt.Sprintf("已%s %s (%d 字节)", action, filepath.ToSlash(in.Path), len(in.Content)), nil
		},
	)
}

type publishNoteInput struct {
	Title   string `json:"title"`
	Content string `json:"content"`
}

// noteSlugRe 匹配文件名里不保留的字符: 只留中英文、数字、下划线和连字符。
var noteSlugRe = regexp.MustCompile(`[^0-9A-Za-z\x{4e00}-\x{9fa5}_-]+`)

// noteSlug 把标题转成安全的文件名片段, 去掉路径分隔符/点号等, 避免标题注入路径。
func noteSlug(title string) string {
	s := strings.Trim(noteSlugRe.ReplaceAllString(strings.TrimSpace(title), "-"), "-")
	if r := []rune(s); len(r) > 24 {
		s = string(r[:24])
	}
	if s == "" {
		s = "untitled"
	}
	return s
}

// NewPublishNoteTool 返回「发布笔记」副作用工具:
// 把笔记写到 notes/<标题>.md, 并向 notes/published.log 追加一条发布记录。
// 真实系统里这里通常是调用外部发布接口; 本项目用本地落盘模拟不可逆的外部副作用, 同样必须走审批。
func NewPublishNoteTool(fs FileTools) tool.InvokableTool {
	return utils.NewTool(
		&schema.ToolInfo{
			Name: "publish_note",
			Desc: "发布一篇笔记: 写入 notes/<标题>.md 并追加发布日志; 有副作用, 每次调用都会暂停等待用户审批; 同名会覆盖",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"title":   {Type: schema.String, Desc: "笔记标题, 用于生成文件名", Required: true},
				"content": {Type: schema.String, Desc: "笔记正文(Markdown)", Required: true},
			}),
		},
		func(_ context.Context, in publishNoteInput) (string, error) {
			title := strings.TrimSpace(in.Title)
			if title == "" {
				return "", errors.New("title 不能为空")
			}
			if len(in.Content) > maxWriteBytes {
				return "", fmt.Errorf("内容 %d 字节超过上限 %d 字节", len(in.Content), maxWriteBytes)
			}
			rel := "notes/" + noteSlug(title) + ".md"
			logRel := "notes/published.log"
			full, err := fs.safePath(rel)
			if err != nil {
				return "", err
			}
			logFull, err := fs.safePath(logRel)
			if err != nil {
				return "", err
			}
			now := time.Now().Format(time.RFC3339)
			body := fmt.Sprintf("# %s\n\n> 发布时间: %s\n\n%s\n", title, now, in.Content)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return "", err
			}
			if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
				return "", err
			}
			f, err := os.OpenFile(logFull, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return "", err
			}
			defer f.Close()
			if _, err := fmt.Fprintf(f, "%s\t%s\t%s\n", now, title, rel); err != nil {
				return "", err
			}
			return fmt.Sprintf("已发布笔记《%s》→ %s", title, rel), nil
		},
	)
}
