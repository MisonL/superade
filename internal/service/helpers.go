package service

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// 分页参数：上限 200，避免一次拉穿。
const (
	defaultLimit = 50
	maxLimit     = 200
)

func clampLimit(n int32) int32 {
	if n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

func marshalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// isUniqueViolation 识别 PG 的 23505，用来把数据库唯一约束翻译成 409。
func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// isCheckViolation 识别 CHECK/枚举约束（23514）。
func isCheckViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "23514" || pe.Code == "22P02")
}

func optStr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

func optStrOr(v, fallback string) *string {
	if strings.TrimSpace(v) == "" {
		v = fallback
	}
	return optStr(v)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
