// Package identity 实现身份抽象与认证流：首启 owner bootstrap、
// login/refresh/logout、邀请接受、成员与角色（SPEC-P1-03 §1、ADR-014 §3）。
// 口令哈希为 argon2id（PHC 字符串格式），存 secret 表（信封加密），不落明文。
package identity

import (
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"crypto/rand"
	"golang.org/x/crypto/argon2"
)

// argon2id 参数（PHC 推荐档：m=64MiB, t=3, p=1）。
const (
	argonMemory  = 64 * 1024 // KiB
	argonIters   = 3
	argonParall  = 1
	argonKeyLen  = 32
	argonSaltLen = 16
	// PasswordMin/Max：下限防弱口令，上限防 argon2 内存放大 DoS。
	PasswordMin = 10
	PasswordMax = 1024
)

var ErrWeakPassword = errors.New("identity: password too short (min 10 chars)")

// HashPassword 生成 $argon2id$v=19$m=...,t=...,p=...$salt$hash。
func HashPassword(password string) (string, error) {
	if len(password) < PasswordMin {
		return "", ErrWeakPassword
	}
	if len(password) > PasswordMax {
		return "", fmt.Errorf("identity: password longer than %d", PasswordMax)
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("identity: salt: %w", err)
	}
	dk := argon2.IDKey([]byte(password), salt, argonIters, argonMemory, uint8(argonParall), argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version, argonMemory, argonIters, argonParall,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

const argon2Version = 19

// VerifyPassword 按编码参数重算并常量时间比较；格式非法返回错误（不误判为“口令错”）。
func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, errors.New("identity: malformed hash")
	}
	var ver int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &ver); err != nil || ver != argon2Version {
		return false, errors.New("identity: unsupported argon2 version")
	}
	var m, t, p uint32
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false, errors.New("identity: bad argon2 params")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, errors.New("identity: bad salt encoding")
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, errors.New("identity: bad hash encoding")
	}
	if m == 0 || t == 0 || p == 0 || m > 1024*1024 { // 上限 1GiB，拒异常参数
		return false, errors.New("identity: implausible argon2 params")
	}
	got := argon2.IDKey([]byte(password), salt, t, m, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// dummyHash 用于用户不存在时消耗同等时间，抹平枚举时序差。
var dummyHash = func() string {
	h, err := HashPassword("dummy-password-for-timing-M9xk2")
	if err != nil {
		panic(err)
	}
	return h
}()

// VerifyTimingSafe 在 missing=true 时跑一次假验证（结果恒为 false）。
func VerifyTimingSafe(password string, stored string, missing bool) (bool, error) {
	if missing {
		if _, err := VerifyPassword(password, dummyHash); err != nil {
			return false, nil
		}
		return false, nil
	}
	return VerifyPassword(password, stored)
}
