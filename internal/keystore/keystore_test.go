package keystore

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeKeyFile(t *testing.T, perm os.FileMode, keys map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "keys.json")
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, perm); err != nil {
		t.Fatal(err)
	}
	return p
}

func goodKeys() map[string]string {
	k := base64.StdEncoding.EncodeToString(make([]byte, 32))
	// 全零 32 字节长度合法（内容无所谓，测试只查装载）。
	return map[string]string{"jwt": k, "chain": k, "data": k}
}

func TestLoadFileRejectsLoosePerms(t *testing.T) {
	p := writeKeyFile(t, 0o644, goodKeys())
	if _, err := LoadFile(p); err == nil {
		t.Fatal("expected permission error for 0644 key file")
	}
}

func TestLoadFileOK(t *testing.T) {
	p := writeKeyFile(t, 0o600, goodKeys())
	s, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	k, err := s.Key("jwt")
	if err != nil || len(k) != 32 {
		t.Fatalf("Key(jwt) = %d bytes, err %v", len(k), err)
	}
}

func TestMissingKeyFailsLoud(t *testing.T) {
	keys := goodKeys()
	delete(keys, "chain")
	p := writeKeyFile(t, 0o600, keys)
	if _, err := LoadFile(p); err == nil {
		t.Fatal("expected error when chain key missing")
	}
}

func TestShortKeyRejected(t *testing.T) {
	keys := goodKeys()
	keys["jwt"] = base64.StdEncoding.EncodeToString([]byte("tooshort"))
	if _, err := LoadFile(writeKeyFile(t, 0o600, keys)); err == nil {
		t.Fatal("expected error for short key")
	}
}

func TestLoadEnv(t *testing.T) {
	v := base64.StdEncoding.EncodeToString(make([]byte, 32))
	t.Setenv("SUPERADE_KEY_JWT", v)
	t.Setenv("SUPERADE_KEY_CHAIN", v)
	t.Setenv("SUPERADE_KEY_DATA", v)
	if _, err := LoadEnv(); err != nil {
		t.Fatalf("LoadEnv: %v", err)
	}
	t.Setenv("SUPERADE_KEY_DATA", "")
	if _, err := LoadEnv(); err == nil {
		t.Fatal("expected error when data key missing from env")
	}
}

func TestKeyReturnsCopy(t *testing.T) {
	s, err := New(map[string][]byte{
		"jwt": make([]byte, 32), "chain": make([]byte, 32), "data": make([]byte, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Key("jwt")
	a[0] = 0xAA
	b, _ := s.Key("jwt")
	if b[0] == 0xAA {
		t.Fatal("Key must return a defensive copy")
	}
}
