package config

import "testing"

// Load 必须 fail-closed：缺库串或缺审计密钥就报错，不给可用的默认值。

func TestLoadRequiresDatabaseURL(t *testing.T) {
	t.Setenv("SUPERADE_AUDIT_CHAIN_KEY", testKey)
	t.Setenv("SUPERADE_DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("缺少 SUPERADE_DATABASE_URL 时不应加载成功")
	}
}

func TestLoadRequiresAuditChainKey(t *testing.T) {
	t.Setenv("SUPERADE_DATABASE_URL", "postgres://x/y")
	for _, v := range []string{"", "   ", "short", "base64:AAAA"} {
		t.Setenv("SUPERADE_AUDIT_CHAIN_KEY", v)
		if _, err := Load(); err == nil {
			t.Fatalf("密钥 %q 不应被接受：审计链没有密钥就等于没有链", v)
		}
	}
}

func TestLoadAcceptsHexAndBase64(t *testing.T) {
	t.Setenv("SUPERADE_DATABASE_URL", "postgres://x/y")
	t.Setenv("SUPERADE_KEY_PROVIDER", "env")

	t.Setenv("SUPERADE_AUDIT_CHAIN_KEY", testKey)
	c, err := Load()
	if err != nil {
		t.Fatalf("hex key: %v", err)
	}
	if len(c.AuditChainKey) < 16 {
		t.Fatalf("hex key decoded to %d bytes", len(c.AuditChainKey))
	}

	t.Setenv("SUPERADE_AUDIT_CHAIN_KEY", "base64:c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0")
	c, err = Load()
	if err != nil {
		t.Fatalf("base64 key: %v", err)
	}
	if string(c.AuditChainKey) != "secret-secret-secret-secret" {
		t.Fatalf("base64 key = %q", c.AuditChainKey)
	}
}

func TestDevTrustHeadersIsOptIn(t *testing.T) {
	t.Setenv("SUPERADE_DATABASE_URL", "postgres://x/y")
	t.Setenv("SUPERADE_KEY_PROVIDER", "env")
	t.Setenv("SUPERADE_AUDIT_CHAIN_KEY", testKey)
	for _, v := range []string{"", "0", "false", "no"} {
		t.Setenv("SUPERADE_DEV_TRUST_HEADERS", v)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.DevTrustHeaders {
			t.Fatalf("DEV_TRUST_HEADERS=%q 不应开启头信任", v)
		}
	}
	t.Setenv("SUPERADE_DEV_TRUST_HEADERS", "1")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.DevTrustHeaders {
		t.Fatal("显式置 1 时应开启")
	}
}

const testKey = "0123456789abcdef0123456789abcdef"
