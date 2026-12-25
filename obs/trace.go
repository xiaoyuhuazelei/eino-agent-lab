// Package obs 通过 Eino Callback 实现全链路 trace 可观测。
package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	modelcb "github.com/cloudwego/eino/components/model"
	toolcb "github.com/cloudwego/eino/components/tool"
)

type startKey struct{}

// Span 是一次模型或工具调用的可观测记录。
type Span struct {
	Time         time.Time `json:"time"`
	Component    string    `json:"component"`
	Name         string    `json:"name"`
	Type         string    `json:"type,omitempty"`
	DurationMs   int64     `json:"duration_ms"`
	PromptTokens int       `json:"prompt_tokens,omitempty"`
	CompTokens   int       `json:"completion_tokens,omitempty"`
	TotalTokens  int       `json:"total_tokens,omitempty"`
	Input        string    `json:"input,omitempty"`
	Output       string    `json:"output,omitempty"`
	Error        string    `json:"error,omitempty"`
}

// Summary 是一次运行的聚合指标。
type Summary struct {
	Spans       int
	ModelCalls  int
	ToolCalls   int
	Errors      int
	TotalTokens int
	DurationMs  int64
	ToolNames   []string
}

// Recorder 收集 Span 并逐条写入 JSONL 文件。
type Recorder struct {
	mu    sync.Mutex
	file  *os.File
	enc   *json.Encoder
	spans []Span
}

// NewRecorder 在 dir 下创建 trace-<id>.jsonl, dir 为空时只留内存。
func NewRecorder(dir, id string) (*Recorder, error) {
	r := &Recorder{}
	if dir == "" {
		r.enc = json.NewEncoder(discardWriter{})
		return r, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("trace-%s.jsonl", id))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	r.file = f
	r.enc = json.NewEncoder(f)
	return r, nil
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// Close 关闭底层文件。
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		return r.file.Close()
	}
	return nil
}

// Handler 返回可直接传给 adk.WithCallbacks 的回调处理器。
func (r *Recorder) Handler() callbacks.Handler {
	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			return context.WithValue(ctx, startKey{}, time.Now())
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput) context.Context {
			r.record(ctx, info, output, "")
			return ctx
		}).
		OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
			r.record(ctx, info, nil, err.Error())
			return ctx
		}).
		Build()
}

func (r *Recorder) record(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput, errMsg string) {
	span := Span{Time: time.Now()}
	if info != nil {
		span.Component = string(info.Component)
		span.Name = info.Name
		span.Type = info.Type
	}
	if start, ok := ctx.Value(startKey{}).(time.Time); ok {
		span.DurationMs = time.Since(start).Milliseconds()
	}
	if errMsg != "" {
		span.Error = errMsg
	}
	if info != nil {
		switch info.Component {
		case components.ComponentOfChatModel:
			if co := modelcb.ConvCallbackOutput(output); co != nil {
				if co.Message != nil {
					span.Output = truncate(co.Message.Content, 400)
				}
				if co.TokenUsage != nil {
					span.PromptTokens = co.TokenUsage.PromptTokens
					span.CompTokens = co.TokenUsage.CompletionTokens
					span.TotalTokens = co.TokenUsage.TotalTokens
				}
			}
		case components.ComponentOfTool:
			if to := toolcb.ConvCallbackOutput(output); to != nil {
				span.Output = truncate(to.Response, 400)
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spans = append(r.spans, span)
	_ = r.enc.Encode(span)
}

// Spans 返回已记录的快照。
func (r *Recorder) Spans() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Span(nil), r.spans...)
}

// Summary 聚合一次运行的关键指标, 供评测报告使用。
func (r *Recorder) Summary() Summary {
	spans := r.Spans()
	var s Summary
	s.Spans = len(spans)
	for _, sp := range spans {
		s.DurationMs += sp.DurationMs
		s.TotalTokens += sp.TotalTokens
		switch sp.Component {
		case string(components.ComponentOfChatModel):
			s.ModelCalls++
		case string(components.ComponentOfTool):
			s.ToolCalls++
			if sp.Name != "" {
				s.ToolNames = append(s.ToolNames, sp.Name)
			}
		}
		if sp.Error != "" {
			s.Errors++
		}
	}
	return s
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}
