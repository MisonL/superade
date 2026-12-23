package crypto

import (
	"bytes"
	"strings"
	"testing"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	e, err := NewEnvelope([]byte(strings.Repeat("d", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := e.Encrypt("key-1", []byte("argon2-hash-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("argon2")) {
		t.Fatal("plaintext leaked into ciphertext")
	}
	pt, err := e.Decrypt("key-1", ct)
	if err != nil || string(pt) != "argon2-hash-secret" {
		t.Fatalf("roundtrip: %q %v", pt, err)
	}
}

func TestEnvelopeAADBinding(t *testing.T) {
	e, _ := NewEnvelope([]byte(strings.Repeat("d", 32)), 1)
	ct, _ := e.Encrypt("key-1", []byte("secret"))
	// 密文搬到别的 key_id 必须解密失败（防跨记录搬移）。
	if _, err := e.Decrypt("key-2", ct); err == nil {
		t.Fatal("AAD not bound to key id")
	}
	// 不同版本派生不同数据密钥。
	e2, _ := NewEnvelope([]byte(strings.Repeat("d", 32)), 2)
	if _, err := e2.Decrypt("key-1", ct); err == nil {
		t.Fatal("different key version must not decrypt")
	}
}

func TestEnvelopeTamper(t *testing.T) {
	e, _ := NewEnvelope([]byte(strings.Repeat("d", 32)), 1)
	ct, _ := e.Encrypt("key-1", []byte("0123456789abcdef"))
	ct[len(ct)-1] ^= 0xFF
	if _, err := e.Decrypt("key-1", ct); err == nil {
		t.Fatal("tampered ciphertext accepted")
	}
}

func TestEnvelopeParamGuard(t *testing.T) {
	if _, err := NewEnvelope([]byte("short"), 1); err == nil {
		t.Fatal("short master key accepted")
	}
	if _, err := NewEnvelope(bytes.Repeat([]byte("k"), 32), 0); err == nil {
		t.Fatal("zero version accepted")
	}
}
