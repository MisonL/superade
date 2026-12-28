package isolation

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareUnitPermissionsAndConfinement(t *testing.T) {
	root := t.TempDir()
	p, err := New(Policy{Root: root, WorkspaceID: "wsA", RunID: "run1"})
	if err != nil {
		t.Fatal(err)
	}
	u, created, err := p.PrepareUnit()
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("首次 PrepareUnit 应报 created=true（调用方据此判定能否接管/清理）")
	}
	// 既有目录再走一遍：必须报 created=false，否则 daemon 会把别人的现场当半成品清掉（MISON-40 F1）。
	if _, created2, err := p.PrepareUnit(); err != nil || created2 {
		t.Fatalf("既有目录 PrepareUnit 应报 created=false: created=%v err=%v", created2, err)
	}
	info, err := os.Stat(u.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("unit dir mode = %o, want 0700", info.Mode().Perm())
	}
	if !strings.Contains(u.Dir, filepath.Join(root, "wsA")) {
		t.Fatalf("unit dir %s not under workspace partition", u.Dir)
	}
	// 分区键注入路径片段必须被拒。
	if _, err := New(Policy{Root: root, WorkspaceID: "../wsB", RunID: "run1"}); err == nil {
		t.Fatal("workspace id with path segment accepted")
	}
	if _, err := New(Policy{Root: root, WorkspaceID: "wsA", RunID: "a/b"}); err == nil {
		t.Fatal("run id with slash accepted")
	}
	// 回收幂等。
	if err := u.Recycle(); err != nil {
		t.Fatal(err)
	}
	if err := u.Recycle(); err != nil {
		t.Fatalf("second recycle: %v", err)
	}
	if _, err := os.Stat(u.Dir); !os.IsNotExist(err) {
		t.Fatal("unit dir still exists after recycle")
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	// 预先把 workspace 分区做成指向外部的 symlink：PrepareUnit 解析后必须发现逸出。
	if err := os.MkdirAll(filepath.Join(root, "ws"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "ws", "run1")); err != nil {
		t.Fatal(err)
	}
	p, _ := New(Policy{Root: root, WorkspaceID: "ws", RunID: "run1"})
	if _, _, err := p.PrepareUnit(); err == nil {
		t.Fatal("symlink escape accepted")
	}
	_ = outside
}

func TestEnvScrubKeepsSecretsOut(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIA-SUPER-SECRET")
	t.Setenv("GITHUB_TOKEN", "ghp_supersecret")
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("MY_RUN_REF", "")
	p, err := New(Policy{
		Root: root, WorkspaceID: "ws", RunID: "r",
		ExtraEnv: []string{"MY_RUN_REF=run-scoped"},
	})
	if err != nil {
		t.Fatal(err)
	}
	u, _, err := p.PrepareUnit()
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(p.Env(u), "\n")
	if strings.Contains(env, "SUPER-SECRET") || strings.Contains(env, "ghp_supersecret") {
		t.Fatalf("secret leaked into child env:\n%s", env)
	}
	if !strings.Contains(env, "MY_RUN_REF=run-scoped") || !strings.Contains(env, "PATH=/usr/bin") {
		t.Fatalf("allowlist vars missing:\n%s", env)
	}
	if !strings.Contains(env, "HOME="+u.Dir) {
		t.Fatalf("HOME not redirected:\n%s", env)
	}
}

func TestEgressProxyAllowAndDeny(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	defer upstream.Close()
	host, _, err := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	px, err := StartEgressProxy([]string{host})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	// 放行的 http 明文目标经代理转发成功。
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustURL(t, px.URL()))}}
	resp, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("allowed egress: %v", err)
	}
	body, _ := readAll(resp.Body)
	resp.Body.Close()
	if body != "pong" {
		t.Fatalf("body = %q", body)
	}

	// 不在 allowlist 的 CONNECT 目标 => 403。
	conn, err := net.Dial("tcp", strings.TrimPrefix(px.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("CONNECT evil.example.com:443 HTTP/1.1\r\nHost: evil.example.com:443\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(line, "403") {
		t.Fatalf("denied CONNECT response = %q", line)
	}
}

func TestEgressProxyWildcardDomain(t *testing.T) {
	m := newAllowMatcher([]string{"*.deepseek.com", "gitlab.internal"})
	if !m.allows("api.deepseek.com:443") || !m.allows("gitlab.internal:80") {
		t.Fatal("allowed hosts denied")
	}
	if m.allows("evil.com") || m.allows("deepseek.com.evil.org") {
		t.Fatal("denied hosts allowed")
	}
}

func TestPrivdropOnlyWhenRoot(t *testing.T) {
	uid := uint32(65534)
	p, _ := New(Policy{Root: t.TempDir(), WorkspaceID: "w", RunID: "r", RunUID: &uid})
	if os.Geteuid() == 0 {
		if p.SysProcAttr() == nil {
			t.Fatal("root run should yield credential")
		}
	} else if p.SysProcAttr() != nil {
		t.Fatal("non-root must not claim privdrop")
	}
	for _, a := range p.Applied(&Unit{}) {
		if a == "privdrop_uid" && os.Geteuid() != 0 {
			t.Fatal("Applied reports privdrop without root")
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func readAll(r interface{ Read([]byte) (int, error) }) (string, error) {
	b := make([]byte, 0, 64)
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		b = append(b, buf[:n]...)
		if err != nil {
			if err.Error() == "EOF" {
				return string(b), nil
			}
			return string(b), nil
		}
	}
}
