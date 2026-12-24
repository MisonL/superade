package observability

// 日志脱敏（ADR-015「日志脱敏」、AGENTS §7/§16：不记录密码/token/密钥类字段）。
//
// 防线放在 slog.Handler 层而不是调用点：调用方漏写一次脱敏就可能泄露凭据，
// 而 handler 层的规则对 JSON/Text、新旧两套出口（slog 与 log.Printf 桥接）
// 一次生效。属性键命中敏感词整值替换；消息文本与字符串值再按模式清扫
// （Bearer 头、key=value、DSN userinfo、裸 JWT）。
//
// 已知边界：深层自定义结构体（非 map/slice）的字段不会逐一反射清扫，
// 这类值请在调用点转成受控 map/字符串再入日志——地基原则不变：
// 外部输入与凭据默认不进日志。

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
)

// redactedPlaceholder 是敏感值被替换后的占位符。
const redactedPlaceholder = "[REDACTED]"

// sensitiveKeyParts 按「规范化后的键名」匹配：小写并去掉 -_ . 与空格，
// 于是 refresh_token/accesstoken/client-secret 都能命中。宁可多遮
// （refresh_interval 这类会被连带遮住），不可漏遮。
var sensitiveKeyParts = []string{
	"password", "passwd", "pwd", "passphrase",
	"token", "secret", "credential", "authorization",
	"apikey", "accesskey", "secretkey", "signingkey", "sessionkey", "privatekey", "clientkey",
	"refresh", "cookie", "signature", "otp", "mfa", "webhookurl",
}

// sensitiveKeyExact 是整词命中的键（子串匹配太宽会误伤，如 key_id 这类引用）。
var sensitiveKeyExact = map[string]bool{"key": true, "auth": true}

func normalizeKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for _, r := range strings.ToLower(k) {
		switch r {
		case '-', '_', '.', ' ':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// keySensitive 报告属性键是否指向凭据类值。
func keySensitive(k string) bool {
	n := normalizeKey(k)
	if sensitiveKeyExact[n] {
		return true
	}
	for _, p := range sensitiveKeyParts {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}

var (
	// "Bearer <token>" / "Basic <b64>"：保留认证方案词，替换凭据本体。
	authSchemeRE = regexp.MustCompile(`(?i)\b(bearer|basic)([\s:=]+)([A-Za-z0-9._~+/=-]{4,})`)
	// password=... / "token": "..." / authorization: ... 之类键值对。
	kvSecretRE = regexp.MustCompile(`(?i)\b(password|passwd|pwd|passphrase|token|secret|refresh|api[-_]?key|access[-_]?key|secret[-_]?key|private[-_]?key|client[-_]?secret|refresh[-_]?token|authorization|credentials?|signature|session[-_]?id|otp)\b(\s*[:=]\s*)([^\s,;]+)`)
	// 连接串 userinfo：scheme://user:pass@ —— 只遮密码段。
	dsnUserinfoRE = regexp.MustCompile(`(?i)([a-z][a-z0-9+.\-]*://[^/@\s:]+):([^/@\s]+)@`)
	// 裸 JWT（三段 base64url），常见于把 refresh/access token 直接打进日志的失误。
	jwtRE = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9._-]{5,}\b`)
)

// scrubText 清扫自由文本里的凭据形态。顺序讲究：先 Bearer/Basic（否则键值对
// 规则会把 "Bearer" 当成值吃掉、token 本体反而漏网），再键值对，
// 然后 DSN userinfo 与裸 JWT。
func scrubText(s string) string {
	if s == "" {
		return s
	}
	s = authSchemeRE.ReplaceAllString(s, "$1$2"+redactedPlaceholder)
	s = kvSecretRE.ReplaceAllString(s, "$1$2"+redactedPlaceholder)
	s = dsnUserinfoRE.ReplaceAllString(s, "$1:"+redactedPlaceholder+"@")
	s = jwtRE.ReplaceAllString(s, redactedPlaceholder)
	return s
}

// scrubAnyValue 递归处理 map/slice/字符串里的敏感键与文本；
// error 按其消息文本清扫（脱敏优先于保留错误包装类型）。
func scrubAnyValue(v any) any {
	switch t := v.(type) {
	case string:
		return scrubText(t)
	case error:
		return scrubText(t.Error())
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if keySensitive(k) {
				out[k] = redactedPlaceholder
				continue
			}
			out[k] = scrubAnyValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(t))
		for k, val := range t {
			if keySensitive(k) {
				out[k] = redactedPlaceholder
				continue
			}
			out[k] = scrubText(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = scrubAnyValue(val)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, val := range t {
			out[i] = scrubText(val)
		}
		return out
	case json.RawMessage:
		return json.RawMessage(scrubText(string(t)))
	}
	return scrubReflectMap(v)
}

// scrubReflectMap 兜住 map[string]X 这种非 any 的映射（反射一次，失败原样返回）。
func scrubReflectMap(v any) any {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return v
	}
	out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		key, ok := iter.Key().Interface().(string)
		if !ok {
			return v
		}
		val := iter.Value().Interface()
		if keySensitive(key) {
			// 值类型可能装不下占位字符串；装不下就删掉整个键值。
			placeholder := reflect.ValueOf(redactedPlaceholder)
			if placeholder.Type().AssignableTo(iter.Value().Type()) {
				out.SetMapIndex(iter.Key(), placeholder)
			}
			continue
		}
		out.SetMapIndex(iter.Key(), reflect.ValueOf(scrubAnyValue(val)))
	}
	return out.Interface()
}

// redactAttr 处理单个属性：敏感键整值替换；组递归；其余按值清扫。
func redactAttr(a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindGroup {
		// 组名（auth/config 这类词）不作为整组抹除的依据：成员各有自己的键，
		// 逐成员判定才能既遮掉组内凭据、又保留可诊断的普通字段。
		// map 形态的嵌套凭据由 scrubAnyValue 按键遮；结构化组按成员键遮。
		g := a.Value.Group()
		out := make([]slog.Attr, 0, len(g))
		for _, ga := range g {
			out = append(out, redactAttr(ga))
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	}
	if keySensitive(a.Key) {
		return slog.String(a.Key, redactedPlaceholder)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, scrubText(a.Value.String()))
	case slog.KindAny:
		return slog.Attr{Key: a.Key, Value: slog.AnyValue(scrubAnyValue(a.Value.Any()))}
	default:
		return a
	}
}

// redactHandler 包一层基础 handler（JSON 或 Text），对每条记录先脱敏再写出。
type redactHandler struct{ base slog.Handler }

func newRedactHandler(base slog.Handler) *redactHandler { return &redactHandler{base: base} }

func (h *redactHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level)
}

func (h *redactHandler) Handle(ctx context.Context, r slog.Record) error {
	clone := slog.NewRecord(r.Time, r.Level, scrubText(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clone.AddAttrs(redactAttr(a))
		return true
	})
	return h.base.Handle(ctx, clone)
}

func (h *redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, redactAttr(a))
	}
	return &redactHandler{base: h.base.WithAttrs(out)}
}

func (h *redactHandler) WithGroup(name string) slog.Handler {
	return &redactHandler{base: h.base.WithGroup(name)}
}
