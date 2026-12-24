package config

import (
	"errors"
	"fmt"
	"os"

	"github.com/superade/superade/internal/keystore"
)

type Config struct {
	HTTPAddr    string
	WSAddr      string
	DatabaseURL string
	RedisAddr   string
	KeyProvider string // file | kms | env
	KeyFile     string
	// WebhookBaseURL 是入站回调对外基址（如 https://ade.example.com）；空 = 不自动配托管侧 hook。
	WebhookBaseURL string
}

// Load 从环境变量读取并校验；缺失关键项直接报错（不静默回退）。
func Load() (Config, error) {
	c := Config{
		HTTPAddr:    getenv("SUPERADE_HTTP_ADDR", ":8080"),
		WSAddr:      getenv("SUPERADE_WS_ADDR", ":8081"),
		DatabaseURL: os.Getenv("SUPERADE_DATABASE_URL"),
		RedisAddr:   getenv("SUPERADE_REDIS_ADDR", "localhost:6379"),
		KeyProvider: getenv("SUPERADE_KEY_PROVIDER", "file"),
		KeyFile:     os.Getenv("SUPERADE_KEY_FILE"),

		WebhookBaseURL: os.Getenv("SUPERADE_WEBHOOK_BASE_URL"),
	}
	if c.DatabaseURL == "" {
		return c, errors.New("config: SUPERADE_DATABASE_URL is required")
	}
	if c.KeyProvider == "file" && c.KeyFile == "" && os.Getenv("SUPERADE_KEY_JWT") == "" {
		return c, errors.New("config: SUPERADE_KEY_FILE (or SUPERADE_KEY_* env) is required when provider=file")
	}
	return c, nil
}

// LoadKeys 按 provider 装载服务端密钥（jwt/chain/data 三把）。
// kms 属 P3 外部 KMS（ADR-014 治理后置），此处显式拒绝而非静默换默认 key。
func (c Config) LoadKeys() (*keystore.Store, error) {
	switch c.KeyProvider {
	case "file":
		if c.KeyFile != "" {
			return keystore.LoadFile(c.KeyFile)
		}
		return keystore.LoadEnv()
	case "env":
		return keystore.LoadEnv()
	case "kms":
		return nil, fmt.Errorf("config: key provider kms not implemented in P1a")
	default:
		return nil, fmt.Errorf("config: unknown key provider %q", c.KeyProvider)
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
