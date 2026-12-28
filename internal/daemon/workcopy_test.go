package daemon

// MISON-40：daemon 侧工作副本生命周期（建副本写归属清单 → 终态即时回收 → 崩溃孤儿下一轮收掉）。
// 本文件不连 server/PG（端到端见 internal/handler/daemonws_pg_test.go）：直接测 prepareWorkdir、
// releaseWorkcopy、gcPass 的装配与安全边界。

import (
	"context"
	"errors"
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

// TestPrepareUnitRefusesForeignIsolatedDir 钉住 MISON-40 F1（隔离布局）：
// 「路径在本 daemon 的布局里」≠「目录是本 daemon 建的」——旧版本崩溃留下的同名目录没有清单，
// 既不能被认领后清掉重建，也不能在 prepareUnit 失败时被 cleanupPreparedDir 顺手递归删。
func TestPrepareUnitRefusesForeignIsolatedDir(t *testing.T) {
	root := t.TempDir()
	c, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t", WorkspaceID: "wsA", Workdir: root,
		EgressAllow: []string{"api.example.com"}, Adapter: harness.ClaudeCodeAdapter{},
		Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// (a) 既有 0700 非空无主目录 → 拒绝接管，内容原样保留，不写清单。
	runA := "01RUNISOFOREIGN0000000000A1"
	dirA := filepath.Join(root, "wsA", runA)
	if err := os.MkdirAll(filepath.Join(dirA, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(dirA, "nested", "precious.txt")
	if err := os.WriteFile(precious, []byte("unpushed work"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.prepareUnit(runA); err == nil {
		t.Fatal("无清单的非空既有目录必须拒绝接管")
	}
	if _, serr := os.Stat(precious); serr != nil {
		t.Fatalf("既有内容不能被清: %v", serr)
	}
	if _, serr := os.Stat(gc.ManifestPath(dirA)); !os.IsNotExist(serr) {
		t.Fatalf("拒绝接管时不应写清单: %v", serr)
	}

	// (b) 既有 0755 非空无主目录 → PrepareUnit 报「权限过宽」，cleanupPreparedDir 不得递归删它。
	runB := "01RUNISOFOREIGN0000000000B2"
	dirB := filepath.Join(root, "wsA", runB)
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	keepB := filepath.Join(dirB, "precious.txt")
	if err := os.WriteFile(keepB, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.prepareUnit(runB); err == nil {
		t.Fatal("权限过宽的既有目录应被 PrepareUnit 拒绝")
	}
	if _, serr := os.Stat(keepB); serr != nil {
		t.Fatalf("PrepareUnit 失败后的清理不得删掉无主既有目录: %v", serr)
	}

	// (c) 既有空目录 → 空壳可安全接管（写 plain 清单），后续照常回收。
	runC := "01RUNISOEMPTY0000000000000C"
	dirC := filepath.Join(root, "wsA", runC)
	if err := os.MkdirAll(dirC, 0o700); err != nil {
		t.Fatal(err)
	}
	u, err := c.prepareUnit(runC)
	if err != nil || u == nil {
		t.Fatalf("空既有目录应可接管: u=%v err=%v", u, err)
	}
	m, merr := gc.ReadManifest(u.Dir)
	if merr != nil || m == nil || m.RunID != runC || m.Kind != gc.KindPlain {
		t.Fatalf("接管后应写本 run 的 plain 清单: m=%v err=%v", m, merr)
	}
	c.releaseWorkcopy(u.Dir)
	if _, serr := os.Lstat(u.Dir); !os.IsNotExist(serr) {
		t.Fatalf("接管后的空壳应可被终态回收: %v", serr)
	}
}

// TestPrepareWorkdirFailureLeavesReclaimableManifest 钉住 MISON-40 F4：
// 归属清单先于 git 动作落盘——git worktree add 中途失败时，留下的是「有清单的半成品」，
// GC 认得、收得掉，不会成为永久无主残账（注册/分支还在而清单没有）。
func TestPrepareWorkdirFailureLeavesReclaimableManifest(t *testing.T) {
	notARepo := t.TempDir() // 不是 git 仓库：git worktree add 必失败
	if err := os.WriteFile(filepath.Join(notARepo, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	c := gcClient(t, root, notARepo)
	runID := "01RUNFAILSTAMP0000000000D1"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(context.Background(), workdir, runID, false); err == nil {
		t.Fatal("指向非 git 仓库时 worktree add 应失败")
	}
	m, err := gc.ReadManifest(workdir)
	if err != nil || m == nil || m.Kind != gc.KindPlain || m.RunID != runID {
		t.Fatalf("失败后应留下本 run 的 plain 清单（可被 GC 认领）: m=%v err=%v", m, err)
	}
	// 窗口=0 的巡检立刻收得掉（否则这就是本 issue 要消灭的残账）。
	c.cfg.GCRetention = -1
	c.gcPass(context.Background())
	if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
		t.Fatalf("失败留下的半成品应可被 GC 回收: %v", serr)
	}
	if _, serr := os.Lstat(gc.ManifestPath(workdir)); !os.IsNotExist(serr) {
		t.Fatalf("半成品清单应被清掉: %v", serr)
	}
}

// TestPrepareWorkdirCloneStampsOwnership 钉住 MISON-40 F4 的 clone 分支：归属清单先落盘，
// git clone 仍能克隆进已存在（已带清单）的空目录，形态升级为 clone，终态可回收。
func TestPrepareWorkdirCloneStampsOwnership(t *testing.T) {
	src := newTestRepo(t)
	root := t.TempDir()
	c, err := New(Config{
		ServerURL: "ws://127.0.0.1:9", Token: "t", WorkspaceID: "wsA",
		Workdir: root, RepoURL: src, Adapter: harness.ClaudeCodeAdapter{},
		Log: log.New(os.Stderr, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runID := "01RUNCLONESTAMP000000000E2"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(context.Background(), workdir, runID, false); err != nil {
		t.Fatalf("clone 进预建目录应成功: %v", err)
	}
	m, merr := gc.ReadManifest(workdir)
	if merr != nil || m == nil || m.Kind != gc.KindClone || m.RunID != runID {
		t.Fatalf("clone 后清单应为 clone 形态: m=%v err=%v", m, merr)
	}
	if _, serr := os.Stat(filepath.Join(workdir, "README.md")); serr != nil {
		t.Fatalf("clone 内容应到位: %v", serr)
	}
	c.releaseWorkcopy(workdir)
	if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
		t.Fatalf("clone 副本应被终态回收: %v", serr)
	}
	if _, serr := os.Lstat(gc.ManifestPath(workdir)); !os.IsNotExist(serr) {
		t.Fatalf("clone 清单应被清掉: %v", serr)
	}
}

// TestRetainWorkcopyKeepsParkedCopyAcrossGC 钉住 MISON-40 F3：非终态退出的副本保留窗口
// 从「进入保留状态」起算——即使保留窗口被配成 0（租约过期即收）且副本早已过窗口，
// 续期后的租约也挡住本轮巡检；租约到期后才被收。
func TestRetainWorkcopyKeepsParkedCopyAcrossGC(t *testing.T) {
	repo := newTestRepo(t)
	c := gcClient(t, t.TempDir(), repo)
	ctx := context.Background()
	runID := "01RUNPARKED0000000000000E1"
	workdir := filepath.Join(c.cfg.Workdir, runID)
	if err := c.prepareWorkdir(ctx, workdir, runID, false); err != nil {
		t.Fatal(err)
	}
	// 做旧：模拟 run 跑了很久才 blocked/断线。
	m, err := gc.ReadManifest(workdir)
	if err != nil || m == nil {
		t.Fatalf("读清单: %v", err)
	}
	m.CreatedAt = time.Now().Add(-48 * time.Hour)
	if err := gc.WriteManifest(workdir, *m); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(workdir, old, old); err != nil {
		t.Fatal(err)
	}

	c.retainWorkcopy(workdir)
	m2, err := gc.ReadManifest(workdir)
	if err != nil || m2 == nil || !m2.LeaseUntil.After(time.Now().UTC()) {
		t.Fatalf("retainWorkcopy 后租约应在未来: m=%v err=%v", m2, err)
	}
	c.cfg.GCRetention = -1 // 「租约过期即收」：没有租约就这一轮被收
	c.gcPass(ctx)
	if _, serr := os.Lstat(workdir); serr != nil {
		t.Fatalf("保留现场的副本不应在租约内被收: %v", serr)
	}
	// 租约到期后才回收。
	m3, _ := gc.ReadManifest(workdir)
	if m3 == nil {
		t.Fatal("副本清单应仍在")
	}
	m3.LeaseUntil = time.Now().Add(-time.Minute)
	if err := gc.WriteManifest(workdir, *m3); err != nil {
		t.Fatal(err)
	}
	c.gcPass(ctx)
	if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
		t.Fatalf("租约到期后应被回收: %v", serr)
	}
}

// TestPrepareWorkdirFirstWriteFailureCleansEmptyDir 钉住 MISON-54 同批项：MkdirAll 之后的首次
// 写归属清单自身失败（磁盘满/权限）不能留下「空的无清单目录」——那种目录 GC 只能按
// kept_unmarked 保留，永远收不到。失败路径补一次 RemoveCreatedUnit（归属证据判据不变：
// 只有空目录或带本 run 清单的半成品才删，非空无主目录仍拒绝）。写清单失败在单测里没有
// 自然触发点，经 writeWorkdirManifest 注入。
func TestPrepareWorkdirFirstWriteFailureCleansEmptyDir(t *testing.T) {
	orig := writeWorkdirManifest
	t.Cleanup(func() { writeWorkdirManifest = orig })
	writeWorkdirManifest = func(string, gc.Manifest) error { return errors.New("写归属清单失败（注入）") }

	t.Run("平铺布局", func(t *testing.T) {
		c := gcClient(t, t.TempDir(), "")
		runID := "01RUNWFAILFLAT00000000F7"
		workdir := filepath.Join(c.cfg.Workdir, runID)
		if err := c.prepareWorkdir(context.Background(), workdir, runID, false); err == nil {
			t.Fatal("注入写清单失败后 prepareWorkdir 应报错")
		}
		if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
			t.Fatalf("首次写清单失败后不应留下空的无清单目录: %v", serr)
		}
	})

	t.Run("隔离布局", func(t *testing.T) {
		c := gcClient(t, t.TempDir(), "")
		runID := "01RUNWFAILISO00000000F8"
		ws := c.cfg.WorkspaceID
		workdir := filepath.Join(c.cfg.Workdir, ws, runID)
		if err := c.prepareWorkdir(context.Background(), workdir, runID, true); err == nil {
			t.Fatal("注入写清单失败后 prepareWorkdir 应报错")
		}
		if _, serr := os.Lstat(workdir); !os.IsNotExist(serr) {
			t.Fatalf("隔离布局不应留下空的无清单目录: %v", serr)
		}
		if _, serr := os.Lstat(filepath.Join(c.cfg.Workdir, ws)); !os.IsNotExist(serr) {
			t.Fatalf("空分区目录应随之清掉: %v", serr)
		}
	})
}
