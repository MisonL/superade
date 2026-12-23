// Package keystore 从环境或本地文件加载服务端密钥材料（JWT 签名、审计链 HMAC、
// 数据信封加密主 key）。密钥不落库、不进日志；缺失或过短直接报错，不静默回退。
// 生产 KMS 属 P3（ADR-014 治理后置），此处 provider 仅 file|env。
package keystore

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// 密钥名称（稳定标识，供 config 与 service 引用）。
const (
	KeyJWT    = "jwt"
	KeyChain  = "chain"
	KeyData   = "data"
	MinLength = 32
)

// Store 是只读密钥表。
type Store struct {
	keys map[string][]byte
}

// fileFormat 是 SUPERADE_KEY_FILE 指向的 JSON：{"jwt":"<base64>","chain":"...","data":"..."}。
type fileFormat map[string]string

// LoadFile 读取 JSON 密钥文件。文件权限不得宽于 0600（组/其他可读则拒载）。
func LoadFile(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("keystore: empty key file path")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("keystore: stat: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("keystore: %s is group/other-readable (perm %o), want 0600", path, fi.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("keystore: read: %w", err)
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("keystore: parse json: %w", err)
	}
	keys := map[string][]byte{}
	for name, v := range f {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("keystore: key %q: %w", name, err)
		}
		keys[name] = b
	}
	return New(keys)
}

// LoadEnv 从环境变量读取（SUPERADE_KEY_JWT / SUPERADE_KEY_CHAIN / SUPERADE_KEY_DATA，
// base64）。适合容器 secret 注入；开发机上命令行不可见（env 不进 ps 参数）。
func LoadEnv() (*Store, error) {
	keys := map[string][]byte{}
	envFor := map[string]string{KeyJWT: "SUPERADE_KEY_JWT", KeyChain: "SUPERADE_KEY_CHAIN", KeyData: "SUPERADE_KEY_DATA"}
	for name, env := range envFor {
		v := os.Getenv(env)
		if v == "" {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("keystore: %s: %w", env, err)
		}
		keys[name] = b
	}
	return New(keys)
}

// New 校验密钥表并返回 Store。必备三把 key 都要存在且 ≥32 字节。
func New(keys map[string][]byte) (*Store, error) {
	for _, name := range []string{KeyJWT, KeyChain, KeyData} {
		if len(keys[name]) < MinLength {
			return nil, fmt.Errorf("keystore: key %q missing or shorter than %d bytes", name, MinLength)
		}
	}
	// 复制一份，防调用方后续改动 keys map 影响运行期。
	cp := make(map[string][]byte, len(keys))
	for k, v := range keys {
		cp[k] = append([]byte(nil), v...)
	}
	return &Store{keys: cp}, nil
}

// Key 返回密钥副本（防止底层切片被外部改写）。未知名报错。
func (s *Store) Key(name string) ([]byte, error) {
	k, ok := s.keys[name]
	if !ok {
		return nil, fmt.Errorf("keystore: unknown key %q", name)
	}
	return append([]byte(nil), k...), nil
}
