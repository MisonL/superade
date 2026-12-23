// Package httpx 提供 REST 传输层的公共件：SPEC-P1-03 §0 错误包络
// {error:{code,message,details}}、安全 JSON 读写与内存令牌桶限流。
package httpx

import (
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

const MaxBody = 1 << 20 // 1 MiB

// Envelope 是统一响应体（错误时 Details 可空）。
type Envelope struct {
	Error *struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	} `json:"error,omitempty"`
	Data any `json:"data,omitempty"`
}

// 错误码字典（稳定契约，SDK 生成依据）。
const (
	CodeUnauthenticated = "unauthenticated"
	CodeForbidden       = "forbidden"
	CodeNotFound        = "not_found"
	CodeInvalidRequest  = "invalid_request"
	CodeConflict        = "conflict"
	CodeWorkspaceReq    = "workspace_required"
	CodeRateLimited     = "rate_limited"
	CodeInternal        = "internal_error"
)

func WriteJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(Envelope{Data: data}); err != nil {
		log.Printf("httpx: write: %v", err)
	}
}

func WriteError(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	e := Envelope{}
	e.Error = &struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	}{Code: code, Message: message, Details: details}
	// 错误信息一律服务端自撰；绝不回显用户原文（可能含凭据）。
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(e); err != nil {
		log.Printf("httpx: write error: %v", err)
	}
}

// DecodeJSON 限制体积并拒绝未知字段（防旧字段静默吞错）。
func DecodeJSON(r *http.Request, dst any) error {
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4096)) }()
	dec := json.NewDecoder(io.LimitReader(r.Body, MaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// ClientIP 取可信来源：仅用直连 RemoteAddr 的 host 部分。
// 自托管场景默认不信任 X-Forwarded-For；部署在反代后需自行在网络层限流。
func ClientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// Limiter 是按 key 的令牌桶（登录/引导/邀请等认证端点，防撞库与刷接口）。
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	rate    float64 // tokens/sec
	burst   float64
	lastGC  time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

func NewLimiter(perMinute int, burst float64) *Limiter {
	return &Limiter{
		buckets: map[string]*bucket{},
		rate:    float64(perMinute) / 60.0,
		burst:   burst,
		lastGC:  time.Now(),
	}
}

// Allow 消耗一个令牌；返回 false 表示应拒绝（429）。
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.lastGC) > 10*time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.seen) > time.Hour {
				delete(l.buckets, k)
			}
		}
		l.lastGC = now
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, seen: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.seen).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.seen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
