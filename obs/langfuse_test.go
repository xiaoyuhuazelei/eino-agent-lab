package obs_test

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"

	"einoagent/agent"
	"einoagent/config"
	"einoagent/obs"
)

func TestNilLangfuseIsNoop(t *testing.T) {
	var lf *obs.Langfuse
	if lf.Enabled() || lf.Handler() != nil {
		t.Fatal("nil Langfuse 应视为未启用")
	}
	ctx := context.Background()
	ctx = lf.StartTrace(ctx, "x", "s") // 不应 panic
	lf.EndTrace(ctx, "o")
	if err := lf.Flush(ctx); err != nil {
		t.Errorf("nil Flush 应返回 nil: %v", err)
	}
	if err := lf.Shutdown(ctx); err != nil {
		t.Errorf("nil Shutdown 应返回 nil: %v", err)
	}
	// 配置不完整也不启用
	got, err := obs.NewLangfuse(ctx, obs.LangfuseConfig{Host: "http://x", PublicKey: "", SecretKey: "s"})
	if err != nil || got != nil {
		t.Errorf("配置不完整应返回 (nil, nil), 实际 (%v, %v)", got, err)
	}
}

func TestMaskSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"key=oc_sk_50c31cf75048_abcdef", "key=***"},
		{"Authorization: Bearer sk-1234567890abcdef", "Authorization: Bearer ***"},
		{"lf keys pk-lf-123456, sk-lf-abcdef", "lf keys ***, ***"},
		{"普通文本 12345 和 sk短不算", "普通文本 12345 和 sk短不算"},
	}
	for _, c := range cases {
		if got := obs.MaskSecrets(c.in); got != c.want {
			t.Errorf("MaskSecrets(%q)=%q, 期望 %q", c.in, got, c.want)
		}
	}
}

// TestLangfuseExportsRealEinoTrace 用一个假 OTLP 收集器验证:
// 真实 Eino Runner 跑一轮问答后, Langfuse handler 确实向 /api/public/otel/v1/traces
// 发出了带 Basic Auth 的 OTLP 请求(不依赖真实 Langfuse 账号)。
func TestLangfuseExportsRealEinoTrace(t *testing.T) {
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"你好，我是测试回答"}}]}`)
	}))
	defer modelSrv.Close()

	var mu sync.Mutex
	var paths, auths []string
	var payloadBytes int
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		payloadBytes += len(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	ctx := context.Background()
	lf, err := obs.NewLangfuse(ctx, obs.LangfuseConfig{
		Host:        collector.URL,
		PublicKey:   "pk-lf-test",
		SecretKey:   "sk-lf-test",
		ServiceName: "eino-agent-lab",
		Environment: "test",
	})
	if err != nil || !lf.Enabled() {
		t.Fatalf("NewLangfuse 应启用: lf=%v err=%v", lf, err)
	}

	runner, err := agent.NewRunner(ctx, config.Config{
		APIKey: "test-key", BaseURL: modelSrv.URL, Model: "fake-model",
		SessionID: "sess-test", Root: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	traceCtx := lf.StartTrace(ctx, "obs-test", "sess-test", "test")
	iter := runner.Query(traceCtx, "你好", adk.WithCallbacks(lf.Handler()))
	answer := ""
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("运行出错: %v", ev.Err)
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		msg, err := ev.Output.MessageOutput.GetMessage()
		if err != nil || msg == nil {
			continue
		}
		if msg.Role == schema.Assistant && msg.Content != "" {
			answer = msg.Content
		}
	}
	if !strings.Contains(answer, "测试回答") {
		t.Fatalf("回答不对: %q", answer)
	}
	lf.EndTrace(traceCtx, answer)

	flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := lf.Flush(flushCtx); err != nil {
		t.Fatalf("Flush 失败: %v", err)
	}
	shutdownCtx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	if err := lf.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown 失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) == 0 {
		t.Fatal("没有收到任何 OTLP 上报请求")
	}
	last := paths[len(paths)-1]
	if !strings.HasSuffix(last, "/api/public/otel/v1/traces") {
		t.Errorf("OTLP 路径不对: %q", last)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	if auths[len(auths)-1] != wantAuth {
		t.Errorf("Basic Auth 不对: 实际 %q", auths[len(auths)-1])
	}
	if payloadBytes == 0 {
		t.Error("OTLP 请求体为空")
	}
}
