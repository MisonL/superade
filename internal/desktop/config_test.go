package desktop

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mapEnv 是测试用环境视图。
type mapEnv map[string]string

func (m mapEnv) Get(k string) string { return m[k] }

func testResolveDeps() ResolveDeps {
	return ResolveDeps{
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
		Self:     func() (string, error) { return "", os.ErrNotExist },
		Exists:   func(string) bool { return false },
	}
}

func TestResolveDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	o, err := Resolve(mapEnv{}, Flags{}, testResolveDeps())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if o.DataDir != filepath.Join(home, ".superade", "desktop") {
		t.Errorf("默认数据目录应为 ~/.superade/desktop，得到 %s", o.DataDir)
	}
	if o.HTTPAddr != DefaultHTTPAddr || o.BaseURL != "http://127.0.0.1:8080" {
		t.Errorf("默认 server 地址: %s / %s", o.HTTPAddr, o.BaseURL)
	}
	if o.DaemonWSURL != "ws://127.0.0.1:8080/api/v1/daemon/ws" {
		t.Errorf("daemon WS 推导: %s", o.DaemonWSURL)
	}
	if o.UIURL != DefaultUIURL {
		t.Errorf("默认 UI 地址: %s", o.UIURL)
	}
	if o.Frontend != FrontendAuto {
		t.Errorf("默认前端策略: %s", o.Frontend)
	}
	if o.LockPath == "" || o.StatePath == "" || o.KeyFile == "" {
		t.Error("锁/状态/密钥路径应全部推导出来")
	}
}

func TestResolvePrecedence(t *testing.T) {
	dir := t.TempDir()
	env := mapEnv{
		"SUPERADE_DESKTOP_DATA_DIR": filepath.Join(dir, "envdir"),
		"SUPERADE_DESKTOP_UI_URL":   "http://127.0.0.1:4000/",
		"SUPERADE_DESKTOP_FRONTEND": FrontendBrowser,
		"SUPERADE_DATABASE_URL":     "postgres://u:p@localhost:5432/db?sslmode=disable",
		"SUPERADE_HTTP_ADDR":        ":9090",
	}
	o, err := Resolve(env, Flags{DataDir: filepath.Join(dir, "flagdir")}, testResolveDeps())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if o.DataDir != filepath.Join(dir, "flagdir") {
		t.Errorf("flag 应压过 env: %s", o.DataDir)
	}
	if o.UIURL != "http://127.0.0.1:4000" {
		t.Errorf("env UI 地址: %s", o.UIURL)
	}
	if o.Frontend != FrontendBrowser {
		t.Errorf("env frontend: %s", o.Frontend)
	}
	if o.DatabaseURL == "" {
		t.Error("数据库 DSN 应透传")
	}
	// 通配监听收敛为回环并留痕（不静默）。
	if o.HTTPAddr != "127.0.0.1:9090" {
		t.Errorf("通配地址应收敛为 127.0.0.1:9090，得到 %s", o.HTTPAddr)
	}
	if len(o.Notices) == 0 {
		t.Error("收敛动作必须进 Notices")
	}
}

func TestResolveKeepsExplicitHost(t *testing.T) {
	env := mapEnv{"SUPERADE_HTTP_ADDR": "10.1.2.3:8080"}
	o, err := Resolve(env, Flags{}, testResolveDeps())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if o.HTTPAddr != "10.1.2.3:8080" || o.BaseURL != "http://10.1.2.3:8080" {
		t.Errorf("显式主机应保留: %s", o.HTTPAddr)
	}
}

func TestResolveErrors(t *testing.T) {
	cases := []struct {
		name string
		env  mapEnv
		f    Flags
	}{
		{"bad http addr", mapEnv{"SUPERADE_HTTP_ADDR": "not-an-addr"}, Flags{}},
		{"bad ui url scheme", mapEnv{}, Flags{UIURL: "file:///etc/passwd"}},
		{"bad ui url host", mapEnv{}, Flags{UIURL: "http://"}},
		{"bad frontend", mapEnv{}, Flags{Frontend: "turbo"}},
	}
	for _, c := range cases {
		if _, err := Resolve(c.env, c.f, testResolveDeps()); err == nil {
			t.Errorf("%s: 期望报错，实际通过", c.name)
		}
	}
}

func TestResolveBinOrder(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "bin", "superade-desktop")
	sibling := filepath.Join(dir, "bin", "superade-server")
	if err := os.MkdirAll(filepath.Dir(sibling), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps := ResolveDeps{
		LookPath: func(name string) (string, error) {
			if name == "superade-server" {
				return "/usr/local/bin/superade-server", nil
			}
			return "", os.ErrNotExist
		},
		Self:   func() (string, error) { return self, nil },
		Exists: defaultExists,
	}
	o, err := Resolve(mapEnv{}, Flags{}, deps)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if o.ServerBin != sibling {
		t.Errorf("同目录兄弟件应优先于 PATH: %s", o.ServerBin)
	}
	if o.DaemonBin != "" {
		t.Errorf("无 daemon 兄弟件且 PATH 无命中时应为空: %s", o.DaemonBin)
	}
	// PATH 兜底。
	deps2 := deps
	deps2.Self = func() (string, error) { return "/nowhere/desktop", nil }
	o2, err := Resolve(mapEnv{}, Flags{}, deps2)
	if err != nil {
		t.Fatal(err)
	}
	if o2.ServerBin != "/usr/local/bin/superade-server" {
		t.Errorf("PATH 兜底: %s", o2.ServerBin)
	}
	// 显式 flag 最高。
	o3, err := Resolve(mapEnv{}, Flags{ServerBin: sibling}, deps2)
	if err != nil {
		t.Fatal(err)
	}
	if o3.ServerBin != sibling {
		t.Errorf("flag 显式指定: %s", o3.ServerBin)
	}
}

func TestEnsureKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	created, err := EnsureKeyFile(path, strings.NewReader(strings.Repeat("A", 96)))
	if err != nil {
		t.Fatalf("EnsureKeyFile: %v", err)
	}
	if !created {
		t.Fatal("首启应生成密钥文件")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("密钥文件权限应 0600，得到 %o", perm)
	}
	raw, _ := os.ReadFile(path)
	var f map[string]string
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("密钥文件应为合法 JSON: %v", err)
	}
	for _, k := range []string{"jwt", "chain", "data"} {
		b, err := base64.StdEncoding.DecodeString(f[k])
		if err != nil || len(b) != 32 {
			t.Errorf("密钥 %s 应为 32 字节 base64，得到 len=%d err=%v", k, len(b), err)
		}
	}
	// 已存在时原样保留。
	created2, err := EnsureKeyFile(path, strings.NewReader(strings.Repeat("B", 96)))
	if err != nil || created2 {
		t.Fatalf("已有密钥文件不应覆盖: created=%v err=%v", created2, err)
	}
	raw2, _ := os.ReadFile(path)
	if string(raw2) != string(raw) {
		t.Error("已有文件内容被改动")
	}
}

func TestKeyEnvReady(t *testing.T) {
	if KeyEnvReady(mapEnv{"SUPERADE_KEY_JWT": "x", "SUPERADE_KEY_CHAIN": "y"}) {
		t.Error("缺 data 不算齐备")
	}
	if !KeyEnvReady(mapEnv{"SUPERADE_KEY_JWT": "x", "SUPERADE_KEY_CHAIN": "y", "SUPERADE_KEY_DATA": "z"}) {
		t.Error("三把齐备应为 true")
	}
}

func TestAgentToken(t *testing.T) {
	dir := t.TempDir()
	o := Options{AgentTokenFile: filepath.Join(dir, "agent-token")}

	if tok, err := AgentToken(mapEnv{"SUPERADE_AGENT_TOKEN": "env-pass-test"}, o); err != nil || tok != "env-pass-test" {
		t.Fatalf("env 优先: %q %v", tok, err)
	}
	if tok, err := AgentToken(mapEnv{}, o); err != nil || tok != "" {
		t.Fatalf("无 env 无文件应返回空: %q %v", tok, err)
	}
	if err := os.WriteFile(o.AgentTokenFile, []byte(" file-pass-test \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := AgentToken(mapEnv{}, o); err != nil || tok != "file-pass-test" {
		t.Fatalf("文件兜底应 trim: %q %v", tok, err)
	}
	if err := os.Chmod(o.AgentTokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AgentToken(mapEnv{}, o); err == nil {
		t.Error("权限过宽的 token 文件必须报错，不能静默使用")
	}
}

func TestNormalizeLoopbackAddrBad(t *testing.T) {
	if _, _, err := normalizeLoopbackAddr("http://127.0.0.1:8080", DefaultHTTPAddr); err == nil {
		t.Error("带 scheme 的输入应报错")
	}
}
