package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Open 建立 pgx 连接池，并以一次带超时的 Ping 验证可用性；失败时关闭池并返回错误。
func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if dsn == "" {
		return nil, errors.New("store: empty database dsn")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
	cfg.MaxConns = 10
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: open pool: %w", err)
	}
	if err := Health(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// Health 以带超时的 Ping 探测数据库可用性，供 /healthz 与启动自检使用。
func Health(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("store: nil pool")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("store: health: %w", err)
	}
	return nil
}
