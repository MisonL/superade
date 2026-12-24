package daemon

// MISON-12：daemon 隔离装配的窄验收 —— 开启 EgressAllow 后 prepareUnit 必须
// 产出 0700 单元目录与洗除环境（含 *_PROXY），且跨 workspace 分区互不可见。

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superade/superade/internal/harness"
)

func TestPrepareUnitWiring(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leak-me-not")
	root := t.TempDir()
	c, err := New(Config{
		ServerURL: "ws://x", Token: "t", WorkspaceID: "wsA", Workdir: root,
		EgressAllow: []string{"api.anthropic.com"}, Adapter: harness.ClaudeCodeAdapter{},
		Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := c.prepareUnit("run1")
	if err != nil {
		t.Fatal(err)
	}
	if u == nil {
		t.Fatal("unit nil with egress configured")
	}
	info, err := os.Stat(u.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	if filepath.Base(filepath.Dir(u.Dir)) != "wsA" {
		t.Fatalf("dir %s not under workspace partition", u.Dir)
	}
	env := strings.Join(u.ChildEnv, "\n")
	if strings.Contains(env, "leak-me-not") {
		t.Fatal("secret leaked to child env")
	}
	if !strings.Contains(env, "HTTPS_PROXY=http://") {
		t.Fatal("egress proxy not wired into child env")
	}
	// 未启用隔离（无 egress/uid）= 保持 MISON-10 行为。
	c2, err := New(Config{ServerURL: "ws://x", Token: "t", WorkspaceID: "wsA",
		Workdir: root, Adapter: harness.ClaudeCodeAdapter{}, Log: log.New(os.Stderr, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	u2, err := c2.prepareUnit("run2")
	if err != nil || u2 != nil {
		t.Fatalf("unconfigured isolation must be no-op: %v %v", u2, err)
	}
}
