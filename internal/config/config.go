package config

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

type Config struct {
	HTTPAddr    string
	WSAddr      string
	DatabaseURL string
	RedisAddr   string
	KeyProvider string // file | kms | env
	KeyFile     string

	// AuditChainKey 是事件脊柱的 HMAC 密钥（SPEC-P1-02 §8：scope=chain_key 的 secret）。
	// 只从环境变量注入，不落盘、不进日志。
	AuditChainKey []byte
	// DevTrustHeaders 显式开启"从请求头读身份"，仅供开发/集成测试；
	// 生产必须由 MISON-9 的 JWT 鉴权接管，届时此开关应为 false。
	DevTrustHeaders bool
}

// Load 从环境变量读取并校验；缺失关键项直接报错（不静默回退）。
func Load() (Config, error) {
	c := Config{
		HTTPAddr:        getenv("SUPERADE_HTTP_ADDR", ":8080"),
		WSAddr:          getenv("SUPERADE_WS_ADDR", ":8081"),
		DatabaseURL:     os.Getenv("SUPERADE_DATABASE_URL"),
		RedisAddr:       getenv("SUPERADE_REDIS_ADDR", "localhost:6379"),
		KeyProvider:     getenv("SUPERADE_KEY_PROVIDER", "file"),
		KeyFile:         os.Getenv("SUPERADE_KEY_FILE"),
		DevTrustHeaders: oneOf(os.Getenv("SUPERADE_DEV_TRUST_HEADERS")),
	}
	if c.DatabaseURL == "" {
		return c, errors.New("config: SUPERADE_DATABASE_URL is required")
	}
	if c.KeyProvider == "file" && c.KeyFile == "" {
		return c, errors.New("config: SUPERADE_KEY_FILE is required when provider=file")
	}
	key, err := parseKey(os.Getenv("SUPERADE_AUDIT_CHAIN_KEY"))
	if err != nil {
		return c, err
	}
	c.AuditChainKey = key
	return c, nil
}

// parseKey 接受 hex 或 base64（含 "base64:" 前缀也可），长度不足 16 字节即拒绝。
func parseKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("config: SUPERADE_AUDIT_CHAIN_KEY is required (审计链密钥，缺失即无法保证可验证的事件脊柱)")
	}
	raw = strings.TrimPrefix(raw, "base64:")
	if b, err := hex.DecodeString(raw); err == nil && len(b) >= 16 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) >= 16 {
		return b, nil
	}
	return nil, fmt.Errorf("config: SUPERADE_AUDIT_CHAIN_KEY 需是 hex 或 base64 且解码后 >=16 字节")
}

func oneOf(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
