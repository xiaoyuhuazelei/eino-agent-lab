package obs_test

import (
	"context"
	"testing"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	modelcb "github.com/cloudwego/eino/components/model"
	toolcb "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"einoagent/obs"
)

// TestRecorderStreamingSpan 验证流式组件(如流式 ChatModel)通过 OnEndWithStreamOutput
// 也能记成一条完整 span: 增量 chunk 拼成 output, 末帧 usage 计入 token, 耗时算到流结束。
func TestRecorderStreamingSpan(t *testing.T) {
	rec, err := obs.NewRecorder("", "")
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	h := rec.Handler()

	modelInfo := &callbacks.RunInfo{Component: components.ComponentOfChatModel, Name: "ChatModel", Type: "OpenAI"}
	ctx := h.OnStart(context.Background(), modelInfo, nil)
	time.Sleep(5 * time.Millisecond)
	stream := schema.StreamReaderFromArray[callbacks.CallbackOutput]([]callbacks.CallbackOutput{
		&modelcb.CallbackOutput{Message: schema.AssistantMessage("你", nil)},
		&modelcb.CallbackOutput{Message: schema.AssistantMessage("好", nil)},
		&modelcb.CallbackOutput{Message: schema.AssistantMessage("", nil), TokenUsage: &modelcb.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13}},
	})
	h.OnEndWithStreamOutput(ctx, modelInfo, stream) // 应立即返回, 后台协程消费副本

	toolInfo := &callbacks.RunInfo{Component: components.ComponentOfTool, Name: "calculator", Type: "Calculator"}
	tctx := h.OnStart(context.Background(), toolInfo, nil)
	h.OnEnd(tctx, toolInfo, &toolcb.CallbackOutput{Response: "4"})

	s := rec.Summary() // 内部等待流式协程收完
	if s.ModelCalls != 1 || s.ToolCalls != 1 {
		t.Fatalf("ModelCalls=%d ToolCalls=%d, 期望 1/1 (%+v)", s.ModelCalls, s.ToolCalls, s)
	}
	if s.TotalTokens != 13 {
		t.Errorf("TotalTokens=%d, 期望 13 (末帧 usage 应被采纳)", s.TotalTokens)
	}
	spans := rec.Spans()
	if len(spans) != 2 {
		t.Fatalf("spans=%d, 期望 2", len(spans))
	}
	byComp := map[string]obs.Span{}
	for _, sp := range spans {
		byComp[sp.Component] = sp
	}
	cm := byComp[string(components.ComponentOfChatModel)]
	if cm.Output != "你好" || cm.PromptTokens != 10 || cm.CompTokens != 3 {
		t.Errorf("流式模型 span 不符: %+v", cm)
	}
	if cm.DurationMs < 5 {
		t.Errorf("流式模型 span 耗时 %dms, 应 >=5ms(算到流结束)", cm.DurationMs)
	}
	tool := byComp[string(components.ComponentOfTool)]
	if tool.Output != "4" || tool.Name != "calculator" {
		t.Errorf("工具 span 不符: %+v", tool)
	}
	if err := rec.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestRecorderDoesNotBlockOnAbandonedStream 被取消/遗弃的流永远收不到 EOF,
// Summary/Close 不能因此无限等待(只等超时后按已完成 span 统计)。
func TestRecorderDoesNotBlockOnAbandonedStream(t *testing.T) {
	rec, err := obs.NewRecorder("", "")
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	h := rec.Handler()
	info := &callbacks.RunInfo{Component: components.ComponentOfChatModel, Name: "ChatModel", Type: "OpenAI"}
	ctx := h.OnStart(context.Background(), info, nil)

	reader, writer := schema.Pipe[callbacks.CallbackOutput](1)
	defer writer.Close() // 测试结束时释放后台协程
	// 不发送任何 chunk、也不关闭 writer: 模拟取消后被遗弃的流
	h.OnEndWithStreamOutput(ctx, info, reader)

	start := time.Now()
	s := rec.Summary()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Summary 被未结束的流阻塞了 %v, 应在上限后返回", elapsed)
	}
	if s.Spans != 0 || s.ModelCalls != 0 {
		t.Errorf("未结束的流不应计入已完成 span: %+v", s)
	}

	start = time.Now()
	if err := rec.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Close 被未结束的流阻塞了 %v", elapsed)
	}
}
