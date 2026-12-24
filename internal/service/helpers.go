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

// maxSearchRunes 截断搜索词：超长查询没有匹配价值（trgm 的代价随模式长度线性涨），
// 截断是显式行为并在测试里钉住，不报错打断列表。
const maxSearchRunes = 128

// searchArgs 把用户搜索词收成 (q, ilikePattern)：去空白后为空 => 双 nil（不过滤、
// 不按相关度排序）。LIKE 元字符在服务端转义（\ 是 LIKE 默认转义符），用户输入里的
// % / _ 按字面子串处理——绝不把原文直接拼进模式。
func searchArgs(q string) (*string, *string) {
	t := strings.TrimSpace(q)
	if t == "" {
		return nil, nil
	}
	if r := []rune(t); len(r) > maxSearchRunes {
		t = string(r[:maxSearchRunes])
	}
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(t)
	pattern := "%" + esc + "%"
	return &t, &pattern
}
