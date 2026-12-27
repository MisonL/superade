package daemon

// MISON-40：daemon 侧工作副本生命周期（建副本写归属清单 → 终态即时回收 → 崩溃孤儿下一轮收掉）。
// 本文件不连 server/PG（端到端见 internal/handler/daemonws_pg_test.go）：直接测 prepareWorkdir、
// releaseWorkcopy、gcPass 的装配与安全边界。

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/daemon/gc"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/harness"
)

func gitAt(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitAt(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, "add", ".")
	gitAt(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// registeredWorktrees 数 git worktree list 的条目（含主检出）。
func registeredWorktrees(t *testing.T, repo string) int {
	t.Helper()
	return strings.Count(gitAt(t, repo, "worktree", "list", "--porcelain"), "worktree ")
}

func gcClient(t *testing.T, workdir, repoDir string) *Client {
	t.Helper()
	c, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t", WorkspaceID: "wsA",
		Workdir: workdir, RepoDir: repoDir, Adapter: harness.ClaudeCodeAdapter{},
		Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestPrepareWorkdirWritesOwnedManifest(t *testing.T) {
	repo := newTestRepo(t)
	c := gcClient(t, t.TempDir(), repo)
	runID := "01RUNWORKCOPY00000000000001"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(context.Background(), workdir, runID, false); err != nil {
		t.Fatalf("prepareWorkdir: %v", err)
	}
	// 分支带 run 标识（ADR-010 §1）+ worktree 已注册 + 清单归属可查。
	branch := gc.RunBranch(runID)
	if out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "refs/heads/"+branch).CombinedOutput(); err != nil {
		t.Fatalf("临时分支 %s 应存在: %v: %s", branch, err, out)
	}
	if registeredWorktrees(t, repo) != 2 {
		t.Fatalf("worktree 应注册: %v", gitAt(t, repo, "worktree", "list"))
	}
	m, err := gc.ReadManifest(workdir)
	if err != nil || m == nil {
		t.Fatalf("归属清单应可读: m=%v err=%v", m, err)
	}
	repoReal := repo
	if real, rerr := filepath.EvalSymlinks(repo); rerr == nil {
		repoReal = real
	}
	if m.Kind != gc.KindWorktree || m.RunID != runID || m.RepoDir != repoReal || m.Branch != branch {
		t.Fatalf("清单内容不符: %+v（repo 应为 %s）", m, repoReal)
	}

	// 终态回收：目录、注册、分支、清单全清（issue 验收口径）。
	c.releaseWorkcopy(workdir)
	if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
		t.Fatal("worktree 目录应被回收")
	}
	if registeredWorktrees(t, repo) != 1 {
		t.Fatalf("worktree 注册表应干净: %v", gitAt(t, repo, "worktree", "list"))
	}
	if _, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "refs/heads/"+branch).CombinedOutput(); err == nil {
		t.Fatal("临时分支应被删除")
	}
	if _, serr := os.Lstat(gc.ManifestPath(workdir)); !os.IsNotExist(serr) {
		t.Fatal("清单应被清掉")
	}
	// 主检出内容完好。
	if got := gitAt(t, repo, "status", "--porcelain"); got != "" {
		t.Fatalf("主检出应无脏改动: %s", got)
	}
}

func TestPrepareWorkdirReuseAndOwnershipGuards(t *testing.T) {
	repo := newTestRepo(t)
	c := gcClient(t, t.TempDir(), repo)
	ctx := context.Background()
	runID := "01RUNRESUME0000000000000002"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(ctx, workdir, runID, false); err != nil {
		t.Fatal(err)
	}
	// 续跑复用：同一 run 再认领不重建（blocked 续跑语义）。
	if err := c.prepareWorkdir(ctx, workdir, runID, false); err != nil {
		t.Fatalf("同 run 复用应成功: %v", err)
	}

	// 别的 run 撞目录名 → 拒绝。
	other := filepath.Join(c.cfg.Workdir, "01RUNFOREIGN0000000000000003")
	if err := c.prepareWorkdir(ctx, other, "01RUNFOREIGN0000000000000003", false); err != nil {
		t.Fatal(err)
	}
	if err := c.prepareWorkdir(ctx, other, "01RUNOTHER0000000000000004", false); err == nil {
		t.Fatal("清单属于别的 run 时必须拒绝复用/覆盖")
	}

	// 无清单同名目录 → 拒绝（不覆盖非本 run 目录）。
	unowned := filepath.Join(c.cfg.Workdir, "01RUNUNOWNED0000000000000005")
	if err := os.MkdirAll(unowned, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unowned, "user-file.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.prepareWorkdir(ctx, unowned, "01RUNUNOWNED0000000000000005", false); err == nil {
		t.Fatal("无归属清单的目录必须拒绝")
	}
	if _, serr := os.Stat(filepath.Join(unowned, "user-file.txt")); serr != nil {
		t.Fatal("无主目录内容不能被动")
	}

	// 半成品（kind=plain 空壳 + 残留文件）→ 本 run 自己的，清掉重建。
	partial := filepath.Join(c.cfg.Workdir, "01RUNPARTIAL0000000000000006")
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gc.WriteManifest(partial, gc.Manifest{RunID: "01RUNPARTIAL0000000000000006", Kind: gc.KindPlain}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "half-clone.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.prepareWorkdir(ctx, partial, "01RUNPARTIAL0000000000000006", false); err != nil {
		t.Fatalf("半成品应清掉重建: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(partial, "half-clone.txt")); !os.IsNotExist(serr) {
		t.Fatal("半成品残留应被清掉")
	}
	m, err := gc.ReadManifest(partial)
	if err != nil || m == nil || m.Kind != gc.KindWorktree {
		t.Fatalf("重建后清单应为 worktree: m=%v err=%v", m, err)
	}
}

func TestGCPassReclaimsCrashOrphanNextRound(t *testing.T) {
	repo := newTestRepo(t)
	root := t.TempDir()
	c := gcClient(t, root, repo)
	ctx := context.Background()
	runID := "01RUNCRASHED0000000000000007"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(ctx, workdir, runID, false); err != nil {
		t.Fatal(err)
	}
	// 模拟进程崩溃：run 不再被本进程追踪，清单 CreatedAt 与目录 mtime 做旧到窗口之外。
	m, err := gc.ReadManifest(workdir)
	if err != nil || m == nil {
		t.Fatalf("读清单: %v", err)
	}
	m.CreatedAt = time.Now().Add(-30 * time.Hour)
	if err := gc.WriteManifest(workdir, *m); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * time.Hour)
	if err := os.Chtimes(workdir, old, old); err != nil {
		t.Fatal(err)
	}

	// 默认 24h 窗口内刚过——本用例把保留窗口收紧到 0（立即），模拟「下一次 GC」。
	c.cfg.GCRetention = -1
	c.gcPass(ctx)
	if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
		t.Fatal("崩溃孤儿应在下一轮 GC 被收掉")
	}
	if registeredWorktrees(t, repo) != 1 {
		t.Fatalf("注册表应干净: %v", gitAt(t, repo, "worktree", "list"))
	}
	branch := gc.RunBranch(runID)
	if _, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "refs/heads/"+branch).CombinedOutput(); err == nil {
		t.Fatal("孤儿临时分支也应被删除")
	}
}

func TestGCPassKeepsActiveRuns(t *testing.T) {
	repo := newTestRepo(t)
	c := gcClient(t, t.TempDir(), repo)
	ctx := context.Background()
	runID := "01RUNACTIVE000000000000000008"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(ctx, workdir, runID, false); err != nil {
		t.Fatal(err)
	}
	// 把目录做旧，但 run 仍在本进程追踪中（未完成）。
	old := time.Now().Add(-30 * time.Hour)
	if err := os.Chtimes(workdir, old, old); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.runs[runID] = &runHandle{runID: runID, in: make(chan protocol.Envelope, 1)}
	c.mu.Unlock()
	c.cfg.GCRetention = -1 // 窗口关掉，验证占用保护本身生效
	c.gcPass(ctx)
	if _, serr := os.Lstat(workdir); serr != nil {
		t.Fatalf("占用中的 run 工作副本绝不能删: %v", serr)
	}
	m, err := gc.ReadManifest(workdir)
	if err != nil || m == nil || m.LeaseUntil.IsZero() {
		t.Fatalf("占用中副本应被续租: m=%v err=%v", m, err)
	}
}

func TestDefaultWorkdirStableRoot(t *testing.T) {
	alt := t.TempDir()
	t.Setenv("TMPDIR", alt)
	c, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t",
		Adapter: harness.ClaudeCodeAdapter{}, Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(alt, "superade-daemon")
	// New 会做 symlink 规范化（macOS 的 /var → /private/var），断言用解析后的同一口径。
	if real, rerr := filepath.EvalSymlinks(want); rerr == nil {
		want = real
	}
	if c.cfg.Workdir != want {
		t.Fatalf("默认根应为 <TMPDIR>/superade-daemon: got %s want %s", c.cfg.Workdir, want)
	}
	if fi, serr := os.Stat(c.cfg.Workdir); serr != nil || !fi.IsDir() {
		t.Fatalf("默认根应固定且已创建: %s", c.cfg.Workdir)
	}
	// 同一 TMPDIR 下两次 New 指向同一根（崩溃残留下次启动才收得到）。
	c2, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t",
		Adapter: harness.ClaudeCodeAdapter{}, Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c2.cfg.Workdir != c.cfg.Workdir {
		t.Fatalf("默认根必须稳定: %s vs %s", c.cfg.Workdir, c2.cfg.Workdir)
	}
}

func TestIsolatedUnitResumeKeepsPermsAndManifest(t *testing.T) {
	repo := newTestRepo(t)
	root := t.TempDir()
	c, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t", WorkspaceID: "wsA",
		Workdir: root, RepoDir: repo, Adapter: harness.ClaudeCodeAdapter{},
		EgressAllow: []string{"api.example.com"},
		Log:         log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	runID := "01RUNISOLATED00000000000009"

	u, err := c.prepareUnit(runID)
	if err != nil || u == nil {
		t.Fatalf("prepareUnit: u=%v err=%v", u, err)
	}
	// 空壳上直接建 worktree：git 接受已存在的空目录，0700 权限保持（MISON-12 不破）。
	if err := c.prepareWorkdir(ctx, u.Dir, runID, true); err != nil {
		t.Fatalf("prepareWorkdir: %v", err)
	}
	fi, serr := os.Stat(u.Dir)
	if serr != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("隔离目录应保持 0700: %v %o", serr, fi.Mode().Perm())
	}
	m, err := gc.ReadManifest(u.Dir)
	if err != nil || m == nil || m.Kind != gc.KindWorktree || m.Branch != gc.RunBranch(runID) {
		t.Fatalf("清单应为 worktree+run 分支: m=%v err=%v", m, err)
	}

	// 续跑：同一 run 再走一遍 prepareUnit + prepareWorkdir——清单不能被降级成 plain，副本复用不重建。
	u2, err := c.prepareUnit(runID)
	if err != nil || u2 == nil {
		t.Fatalf("续跑 prepareUnit: u=%v err=%v", u2, err)
	}
	m2, err := gc.ReadManifest(u2.Dir)
	if err != nil || m2 == nil || m2.Kind != gc.KindWorktree {
		t.Fatalf("续跑不得把 worktree 清单覆盖成 plain: m=%v err=%v", m2, err)
	}
	if err := c.prepareWorkdir(ctx, u2.Dir, runID, true); err != nil {
		t.Fatalf("续跑复用应成功: %v", err)
	}
	if registeredWorktrees(t, repo) != 2 {
		t.Fatalf("续跑不应重建 worktree: %v", gitAt(t, repo, "worktree", "list"))
	}

	// 终态回收：全清。
	c.releaseWorkcopy(u2.Dir)
	if _, serr := os.Lstat(u2.Dir); !os.IsNotExist(serr) {
		t.Fatal("隔离单元目录应被回收")
	}
	if registeredWorktrees(t, repo) != 1 {
		t.Fatalf("注册表应干净: %v", gitAt(t, repo, "worktree", "list"))
	}
}
