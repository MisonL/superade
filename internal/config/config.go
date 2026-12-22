package config

import (
	"errors"
	"os"
)

type Config struct {
	HTTPAddr    string
	WSAddr      string
	DatabaseURL string
	RedisAddr   string
	KeyProvider string // file | kms | env
	KeyFile     string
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
	}
	if c.DatabaseURL == "" {
		return c, errors.New("config: SUPERADE_DATABASE_URL is required")
	}
	if c.KeyProvider == "file" && c.KeyFile == "" {
		return c, errors.New("config: SUPERADE_KEY_FILE is required when provider=file")
	}
	return c, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
