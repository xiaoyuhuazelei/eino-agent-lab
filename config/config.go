// Package config 加载模型接入配置, 支持 .env 与环境变量。
package config

import (
	"bufio"
	"errors"
	"os"
	"strings"
)

// Config 是运行 Eino Agent 所需的全部配置。
type Config struct {
	APIKey    string
	BaseURL   string
	Model     string
	SessionID string
	Root      string // 文件工具的工作根目录

	// Langfuse 远端 trace(可选): 三项都配齐才启用, 否则只写本地 JSONL。
	LangfuseHost      string
	LangfusePublicKey string
	LangfuseSecretKey string
}

// LangfuseEnabled 三项都配齐才启用 Langfuse 上报。
func (c Config) LangfuseEnabled() bool {
	return c.LangfuseHost != "" && c.LangfusePublicKey != "" && c.LangfuseSecretKey != ""
}

// Load 读取 .env(若存在) 与环境变量, 环境变量优先。
func Load() (Config, error) {
	_ = loadDotEnv(".env")
	cfg := Config{
		APIKey:            strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")),
		BaseURL:           strings.TrimSpace(os.Getenv("DEEPSEEK_BASE_URL")),
		Model:             strings.TrimSpace(os.Getenv("DEEPSEEK_MODEL")),
		SessionID:         strings.TrimSpace(os.Getenv("AGENT_SESSION_ID")),
		LangfuseHost:      strings.TrimSpace(os.Getenv("LANGFUSE_HOST")),
		LangfusePublicKey: strings.TrimSpace(os.Getenv("LANGFUSE_PUBLIC_KEY")),
		LangfuseSecretKey: strings.TrimSpace(os.Getenv("LANGFUSE_SECRET_KEY")),
	}
	if cfg.APIKey == "" {
		return cfg, errors.New("未找到 DEEPSEEK_API_KEY: 设置环境变量或在 .env 中填写")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.deepseek.com"
	}
	// go-openai 会自行拼接 /chat/completions, 因此统一归一化成 base 地址。
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/chat/completions")
	if cfg.Model == "" {
		if strings.Contains(cfg.BaseURL, "opencode.ai") {
			cfg.Model = "deepseek-v4.1-flash"
		} else {
			cfg.Model = "deepseek-flash"
		}
	}
	if cfg.SessionID == "" {
		cfg.SessionID = "eino-agent-lab"
	}
	// 只填了 key 没填 host 时, 默认走 Langfuse Cloud(EU 区)
	if cfg.LangfuseHost == "" && cfg.LangfusePublicKey != "" && cfg.LangfuseSecretKey != "" {
		cfg.LangfuseHost = "https://cloud.langfuse.com"
	}
	root, err := os.Getwd()
	if err != nil {
		return cfg, err
	}
	cfg.Root = root
	return cfg, nil
}

// IsOpenCode 判断当前端点是否需要 x-opencode-session 请求头。
func (c Config) IsOpenCode() bool {
	return strings.Contains(c.BaseURL, "opencode.ai")
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return sc.Err()
}
