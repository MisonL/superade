// Package ids 生成可排序的 128 位字符串主键（ULID 形态：48bit 毫秒时间 + 80bit 随机，
// Crockford base32 编码，26 字符）。自实现，无第三方依赖，遵 ADR-003 clean-room。
package ids

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"time"
)

// crockford32 是 Crockford base32 字母表（不含 I/L/O/U，避免视觉歧义）。
const crockford32 = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var mu sync.Mutex

// New 返回按时间前缀可排序的新 ID。同一毫秒内依赖随机部分区分。
func New() string {
	mu.Lock()
	defer mu.Unlock()
	var b [16]byte
	var t8 [8]byte
	binary.BigEndian.PutUint64(t8[:], uint64(time.Now().UnixMilli()))
	copy(b[0:6], t8[2:8]) // 48bit 毫秒时间
	if _, err := rand.Read(b[6:]); err != nil {
		// 熵源失败必须显式暴露，而不是静默降级为弱随机。
		panic(fmt.Sprintf("ids: entropy source failed: %v", err))
	}
	return encode(b)
}

// encode 把 128bit 编成 26 个 5bit 字符（高位在先；整体视作 130bit，前 2bit 补零）。
func encode(b [16]byte) string {
	var out [26]byte
	for i := 0; i < 26; i++ {
		var v uint32
		for k := 0; k < 5; k++ {
			p := i*5 + k // 130bit 序列中的位序，0 为最高位
			var bitVal uint32
			if src := p - 2; src >= 0 { // 0、1 位是补零
				byteIdx := src / 8
				bitOff := 7 - src%8
				bitVal = uint32((b[byteIdx] >> bitOff) & 1)
			}
			v = v<<1 | bitVal
		}
		out[i] = crockford32[v]
	}
	return string(out[:])
}

// Valid 判断字符串是否是合法形态（长度 26、字符全在字母表内）。
func Valid(s string) bool {
	if len(s) != 26 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 32
		}
		found := false
		for j := 0; j < 32; j++ {
			if crockford32[j] == c {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
