package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Canonical 按 RFC8785（JSON Canonicalization Scheme）序列化一个 JSON 值：
// 对象键按 UTF-16 码元升序、无多余空白、数字用 ES6 Number.toString 最短形式。
// 哈希必须对同一逻辑事件字节稳定，否则写侧与校验侧算出的链哈希不一致。
//
// 入参允许 map[string]any / []any / string / bool / nil / json.Number /
// float64 / int64；其它类型返回错误，避免把不可控的 Go 表示写进链里。
func Canonical(v any) ([]byte, error) {
	var b strings.Builder
	if err := writeCanonical(&b, v); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func writeCanonical(b *strings.Builder, v any) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(escapeString(t))
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return fmt.Errorf("audit: bad number %q", t.String())
		}
		b.WriteString(canonicalNumber(f))
	case float64:
		b.WriteString(canonicalNumber(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case int:
		b.WriteString(strconv.Itoa(t))
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(escapeString(k))
			b.WriteByte(':')
			if err := writeCanonical(b, t[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case json.RawMessage:
		// 空 payload 归一成 {}，与写进 JSONB 后再读回来的值一致。
		if len(t) == 0 {
			b.WriteString("{}")
			return nil
		}
		var d any
		dec := json.NewDecoder(strings.NewReader(string(t)))
		dec.UseNumber()
		if err := dec.Decode(&d); err != nil {
			return fmt.Errorf("audit: payload not JSON: %w", err)
		}
		return writeCanonical(b, d)
	default:
		return fmt.Errorf("audit: unsupported type %T in canonical form", v)
	}
	return nil
}

// canonicalNumber 输出 ES6 Number.toString 的最短十进制形式（整数不带小数点）。
func canonicalNumber(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null" // JSON 规范里 NaN/Inf 不可表示，ES6 同样输出 null
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// lessUTF16 按 UTF-16 码元比较字符串（RFC8785 的键序），不是简单的字节序。
func lessUTF16(a, b string) bool {
	au, bu := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(au) && i < len(bu); i++ {
		if au[i] != bu[i] {
			return au[i] < bu[i]
		}
	}
	return len(au) < len(bu)
}

// escapeString 按 ES6 JSON.stringify 的规则加引号：仅转义引号、反斜杠、
// 常见控制符与 <0x20 的码位，其余字符原样输出（含非 ASCII）。
func escapeString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// MustCanonicalObject 是测试与内部构造用的快捷方式；出错即 panic（调用方只传字面量）。
func MustCanonicalObject(m map[string]any) []byte {
	b, err := Canonical(m)
	if err != nil {
		panic(err)
	}
	return b
}

// ErrChainBroken 表示链校验失败；Details 由调用方补充位置信息。
var ErrChainBroken = errors.New("audit: chain broken")
