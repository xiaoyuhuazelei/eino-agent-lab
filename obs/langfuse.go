package obs

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/cloudwego/eino-ext/callbacks/langfuse/v2"
	"github.com/cloudwego/eino/callbacks"
)

// LangfuseConfig 是启用 Langfuse 远端 trace 所需的配置(来自 LANGFUSE_* 环境变量)。
type LangfuseConfig struct {
	Host        string
	PublicKey   string
	SecretKey   string
	ServiceName string
	Release     string
	Environment string
	Tags        []string
}

// Langfuse 封装 Eino 官方 Langfuse v2 回调: 把 Eino Callback 转成 OTel span,
// 经 OTLP/HTTP 发到 <Host>/api/public/otel/v1/traces (Langfuse v4 observation 模型)。
//
// 它只是「第二路输出」: 本地 JSONL 与 Summary 仍由 Recorder 承担, 因为 eval 断言依赖 Summary。
// nil *Langfuse 合法——所有方法都是空操作, 未配置时调用方不用写 if。
type Langfuse struct {
	h    *langfuse.CallbackHandler
	Host string
}

// NewLangfuse 按配置创建上报器; 配置不完整时返回 (nil, nil), 调用方按「未启用」处理。
func NewLangfuse(ctx context.Context, cfg LangfuseConfig) (*Langfuse, error) {
	if cfg.Host == "" || cfg.PublicKey == "" || cfg.SecretKey == "" {
		return nil, nil
	}
	svc := cfg.ServiceName
	if svc == "" {
		svc = "eino-agent-lab"
	}
	h, err := langfuse.NewHandler(ctx, &langfuse.Config{
		Host:        cfg.Host,
		PublicKey:   cfg.PublicKey,
		SecretKey:   cfg.SecretKey,
		ServiceName: svc,
		Environment: cfg.Environment,
		Release:     cfg.Release,
		Tags:        cfg.Tags,
		Timeout:     10 * time.Second,
		// 默认会把 Eino Agent 内部的 Chain / ReAct Graph / Lambda 包装层也报成 span;
		// 折叠后大幅减少噪声(真实 trace 里仍会保留 ToolNode / AfterToolCalls 等少量框架节点)。
		CollapseAgentInternalSpans: true,
		// 发送前脱敏: 模型读过 .env 或工具输出里出现密钥样式时替换成 ***
		MaskFunc: MaskSecrets,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 Langfuse 回调失败: %w", err)
	}
	return &Langfuse{h: h, Host: cfg.Host}, nil
}

// Enabled 返回是否启用了远端上报。
func (l *Langfuse) Enabled() bool { return l != nil && l.h != nil }

// Handler 返回可传给 adk.WithCallbacks 的回调处理器; 未启用时返回 nil。
func (l *Langfuse) Handler() callbacks.Handler {
	if !l.Enabled() {
		return nil
	}
	return l.h
}

// StartTrace 开启一条 Langfuse trace(应用根 observation), 返回带 trace 上下文的 ctx。
func (l *Langfuse) StartTrace(ctx context.Context, name, sessionID string, tags ...string) context.Context {
	if !l.Enabled() {
		return ctx
	}
	opts := []langfuse.TraceOption{langfuse.WithName(name)}
	if sessionID != "" {
		opts = append(opts, langfuse.WithSessionID(sessionID))
	}
	if len(tags) > 0 {
		opts = append(opts, langfuse.WithTags(tags...))
	}
	return l.h.StartTrace(ctx, opts...)
}

// EndTrace 写入根输出并请求结束 trace(会等活跃子 span 结束)。可重复调用。
func (l *Langfuse) EndTrace(ctx context.Context, output string) {
	if !l.Enabled() {
		return
	}
	l.h.EndTrace(ctx, output)
}

// Flush 强制把缓冲的 span 发出去; 每轮问答结束后调用, 保证短命 CLI 进程不丢 trace。
func (l *Langfuse) Flush(ctx context.Context) error {
	if !l.Enabled() {
		return nil
	}
	return l.h.Flush(ctx)
}

// Shutdown 结束未关闭的根 trace、排空队列并关闭 provider; 进程退出前调用。
func (l *Langfuse) Shutdown(ctx context.Context) error {
	if !l.Enabled() {
		return nil
	}
	return l.h.Shutdown(ctx)
}

// secretRe 匹配密钥样式: oc_sk_... / sk-...(含 sk-lf-...) / pk-lf-...
var secretRe = regexp.MustCompile(`(?:oc_sk_|sk-lf-|pk-lf-|sk-)[A-Za-z0-9_-]{6,}`)

// MaskSecrets 把文本里像密钥的片段替换成 ***, 防止 trace 外泄 .env 内容。
// 这是兜底: 文件工具本身已经拒绝读 .env, 但模型可能从别处复述密钥。
func MaskSecrets(s string) string {
	return secretRe.ReplaceAllString(s, "***")
}
