package config

import (
	"testing"
)

func TestLoadNormalizesBaseURL(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("DEEPSEEK_BASE_URL", "https://opencode.ai/inference/go/openai/v1/chat/completions")
	t.Setenv("DEEPSEEK_MODEL", "")
	t.Setenv("AGENT_SESSION_ID", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Errorf("BaseURL 应去掉 /chat/completions 后缀, 实际 %q", cfg.BaseURL)
	}
	if cfg.Model != "deepseek-v4.1-flash" {
		t.Errorf("opencode 端点应默认 deepseek-v4.1-flash, 实际 %q", cfg.Model)
	}
	if !cfg.IsOpenCode() {
		t.Error("应识别为 OpenCode 端点")
	}
	if cfg.SessionID != "eino-agent-lab" {
		t.Errorf("默认 session id 不对: %q", cfg.SessionID)
	}
}

func TestLoadRequiresKey(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	if _, err := Load(); err == nil {
		t.Error("缺少 key 应报错")
	}
}

func TestLoadLangfuseOptional(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("LANGFUSE_HOST", "")
	t.Setenv("LANGFUSE_PUBLIC_KEY", "")
	t.Setenv("LANGFUSE_SECRET_KEY", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LangfuseEnabled() {
		t.Error("未配置 LANGFUSE_* 时不应启用 Langfuse")
	}
}

func TestLoadLangfuseDefaultsHost(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("LANGFUSE_HOST", "")
	t.Setenv("LANGFUSE_PUBLIC_KEY", "pk-lf-test")
	t.Setenv("LANGFUSE_SECRET_KEY", "sk-lf-test")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.LangfuseEnabled() {
		t.Error("填了公钥/私钥后应启用 Langfuse")
	}
	if cfg.LangfuseHost != "https://cloud.langfuse.com" {
		t.Errorf("未填 host 时应默认 Cloud, 实际 %q", cfg.LangfuseHost)
	}
}
