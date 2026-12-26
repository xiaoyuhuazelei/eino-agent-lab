// Package obs 通过 Eino Callback 实现全链路 trace 可观测。
package obs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	modelcb "github.com/cloudwego/eino/components/model"
	toolcb "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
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

// streamWaitTimeout 是 Summary/Close 等待后台流式回调的上限。
// 正常流式调用在事件流结束前就已读到 EOF; 只有被取消/被遗弃的流可能永远收不到 EOF,
// 不能让它把本轮统计或 CLI 退出卡住。
const streamWaitTimeout = time.Second

// Recorder 收集 Span 并逐条写入 JSONL 文件。
type Recorder struct {
	mu     sync.Mutex
	file   *os.File
	enc    *json.Encoder
	spans  []Span
	closed bool
	wg     sync.WaitGroup // 流式回调: chunk 收完才落 span, Summary/Close 需等待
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
	r.waitStreams() // 等流式 span 落盘后再关文件(超时则放弃未结束的流)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.file != nil {
		return r.file.Close()
	}
	return nil
}

// waitStreams 等待后台流式协程收完; 超过上限说明有流被取消/遗弃后收不到 EOF, 返回 false 不再等。
func (r *Recorder) waitStreams() bool {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(streamWaitTimeout):
		return false
	}
}

// Handler 返回可直接传给 adk.WithCallbacks 的回调处理器。
// 非流式走 OnEnd, 流式组件走 OnEndWithStreamOutput(拿到的是 chunk 流, 需异步收完再记账)。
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
		OnEndWithStreamOutputFn(func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
			if output == nil {
				return ctx
			}
			// 回调在流对象刚创建时同步触发, 此时同步读副本会和主消费方互相等待而卡死;
			// 框架给每个 handler 独立副本, 所以在后台协程消费到 EOF 并 Close。
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				r.recordStream(ctx, info, output)
			}()
			return ctx
		}).
		Build()
}

// recordStream 消费流式副本, 把增量 chunk 拼成一次完整调用记录(耗时算到流结束)。
func (r *Recorder) recordStream(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) {
	defer output.Close()
	span := baseSpan(info)
	var text strings.Builder
	var usage *modelcb.TokenUsage
	for {
		chunk, err := output.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			span.Error = err.Error()
			break
		}
		if info == nil {
			continue
		}
		switch info.Component {
		case components.ComponentOfChatModel:
			if co := modelcb.ConvCallbackOutput(chunk); co != nil {
				if co.Message != nil && co.Message.Content != "" {
					text.WriteString(co.Message.Content)
				}
				// 流式下 usage 通常只在最后一个 chunk 给出; 取最近一次非零值
				if co.TokenUsage != nil && (co.TokenUsage.TotalTokens > 0 || co.TokenUsage.PromptTokens > 0 || co.TokenUsage.CompletionTokens > 0) {
					u := *co.TokenUsage
					usage = &u
				}
			}
		case components.ComponentOfTool:
			if to := toolcb.ConvCallbackOutput(chunk); to != nil && to.Response != "" {
				text.WriteString(to.Response)
			}
		}
	}
	if text.Len() > 0 {
		span.Output = truncate(text.String(), 400)
	}
	if usage != nil {
		span.PromptTokens = usage.PromptTokens
		span.CompTokens = usage.CompletionTokens
		span.TotalTokens = usage.TotalTokens
	}
	stampSpan(ctx, &span)
	r.appendSpan(span)
}

// baseSpan 填好组件标识; 输出/耗时由调用方补。
func baseSpan(info *callbacks.RunInfo) Span {
	var span Span
	if info != nil {
		span.Component = string(info.Component)
		span.Name = info.Name
		span.Type = info.Type
	}
	return span
}

// stampSpan 在调用结束/流读完后填入结束时间与耗时。
func stampSpan(ctx context.Context, span *Span) {
	span.Time = time.Now()
	if start, ok := ctx.Value(startKey{}).(time.Time); ok {
		span.DurationMs = time.Since(start).Milliseconds()
	}
}

func (r *Recorder) record(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput, errMsg string) {
	span := baseSpan(info)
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
	stampSpan(ctx, &span)
	r.appendSpan(span)
}

func (r *Recorder) appendSpan(span Span) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return // 已 Close: 被取消的流迟到收完, 不再写入
	}
	r.spans = append(r.spans, span)
	_ = r.enc.Encode(span)
}

// Spans 返回已记录的快照(等待流式回调的后台协程收完, 最多等 streamWaitTimeout)。
func (r *Recorder) Spans() []Span {
	r.waitStreams()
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
