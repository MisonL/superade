// Package ids 生成业务主键：128 位 ULID 形态（48bit 毫秒时间 + 80bit 随机），
// 用 Crockford base32 编成 26 个字符。自实现，无第三方依赖（ADR-003 clean-room）。
package ids

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"time"
)

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford base32：不含 I/L/O/U

var (
	mu       sync.Mutex
	lastMS   uint64
	lastRand [10]byte
)

// New 返回时间前缀可排序的 ID。同一毫秒内把随机部分 +1，
// 让并发写入的字典序与生成顺序一致（避免同毫秒倒挂）。
func New() string {
	mu.Lock()
	defer mu.Unlock()

	ms := uint64(time.Now().UnixMilli())
	if ms == lastMS {
		bump(&lastRand)
	} else {
		if _, err := rand.Read(lastRand[:]); err != nil {
			// 熵源不可用必须显式失败：静默降级成弱随机会让主键可预测、可碰撞。
			panic(errors.New("ids: entropy source unavailable: " + err.Error()))
		}
		lastMS = ms
	}

	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], ms<<16) // 高 48bit 是毫秒时间；低 16bit 留给随机部分
	copy(b[6:16], lastRand[:])
	return encode(b)
}

// Valid 报告 s 是否是 26 字符的合法形态（大小写不敏感）。
func Valid(s string) bool {
	if len(s) != 26 {
		return false
	}
	u := strings.ToUpper(s)
	for i := 0; i < len(u); i++ {
		if strings.IndexByte(alphabet, u[i]) < 0 {
			return false
		}
	}
	return true
}

// encode 把 128bit 按 5bit 一组编成 26 字符（130bit，高位补 2 个 0）。
func encode(b [16]byte) string {
	var out [26]byte
	for i := 0; i < 26; i++ {
		var v uint32
		for k := 0; k < 5; k++ {
			var bitVal uint32
			if src := i*5 + k - 2; src >= 0 {
				bitVal = uint32((b[src/8] >> (7 - uint(src%8))) & 1)
			}
			v = v<<1 | bitVal
		}
		out[i] = alphabet[v]
	}
	return string(out[:])
}

// bump 把 80bit 随机部分按大端 +1（溢出回绕由同毫秒写入量不可能达到 2^80 保证）。
func bump(p *[10]byte) {
	for i := len(p) - 1; i >= 0; i-- {
		p[i]++
		if p[i] != 0 {
			return
		}
	}
}
