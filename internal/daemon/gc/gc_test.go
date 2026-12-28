package gc

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// MISON-40 验收（负向 + 正向）：只回收根下带归属清单的工作副本；dry-run 只列清单；
// 拒绝越界根（空值/文件系统根/主目录/仓库根）；worktree 摘注册 → 删分支 → 删目录 → 清清单
// 的顺序正确，注册表干净；租约/保留窗口/占用中不动；孤儿（含只残留清单）下一轮收掉。

func gitCmd(t *testing.T, dir string, args ...string) string {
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

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitCmd(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", ".")
	gitCmd(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// worktreeList 返回仓库注册的 worktree 路径列表（不含主检出）。
func worktreeList(t *testing.T, repo string) []string {
	t.Helper()
	out := gitCmd(t, repo, "worktree", "list", "--porcelain")
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			p = strings.TrimSpace(p)
			if real, err := filepath.EvalSymlinks(p); err == nil {
				p = real
			}
			paths = append(paths, p)
		}
	}
	return paths
}

func branchExists(t *testing.T, repo, branch string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

// makeWorkcopy 按 daemon 的方式造一个 run 工作副本：清单 + git worktree add -B superade/run/<runID>。
func makeWorkcopy(t *testing.T, root, repo, runID string) (dir string) {
	t.Helper()
	dir = filepath.Join(root, runID)
	branch := RunBranch(runID)
	gitCmd(t, repo, "worktree", "add", "-B", branch, dir, "HEAD")
	if err := WriteManifest(dir, Manifest{
		RunID: runID, Kind: KindWorktree, RepoDir: repo, Branch: branch, CreatedAt: time.Now().UTC().Add(-2 * DefaultRetention),
	}); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	// 把目录 mtime 也做旧，模拟「久未活动」的孤儿（Retention 按 max(CreatedAt, mtime) 算）。
	old := time.Now().Add(-2 * DefaultRetention)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPassReclaimsWorktreeAndBranch(t *testing.T) {
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNRECLAIM0000000000000A"
	dir := makeWorkcopy(t, root, repo, runID)
	if len(worktreeList(t, repo)) != 2 {
		t.Fatalf("前置：应有主检出 + 1 个 worktree，实际 %v", worktreeList(t, repo))
	}

	rep, err := Pass(Options{Ctx: context.Background(), Root: root, Now: time.Now, Retention: DefaultRetention})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Worktrees != 1 || rep.Branches != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("worktree 目录应被回收: %v", err)
	}
	if _, err := os.Lstat(ManifestPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("清单应被清掉: %v", err)
	}
	if branchExists(t, repo, RunBranch(runID)) {
		t.Fatalf("临时分支 %s 应被删除", RunBranch(runID))
	}
	if got := worktreeList(t, repo); len(got) != 1 {
		t.Fatalf("worktree 注册表应干净，实际 %v", got)
	}
}

func TestDryRunListsWithoutTouching(t *testing.T) {
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNRECLAIM0000000000000B"
	dir := makeWorkcopy(t, root, repo, runID)

	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: DefaultRetention, DryRun: true})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.DryRun != true {
		t.Fatalf("dry-run 应报计划 1 条: %+v", rep)
	}
	if len(rep.Actions) != 1 || rep.Actions[0].Decision != "reclaim" {
		t.Fatalf("actions = %+v", rep.Actions)
	}
	steps := strings.Join(rep.Actions[0].Steps, " | ")
	if !strings.Contains(steps, "would worktree-remove") || !strings.Contains(steps, "would branch-delete") {
		t.Fatalf("dry-run 计划应列出摘 worktree 与删分支: %s", steps)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("dry-run 不应删除目录: %v", err)
	}
	if !branchExists(t, repo, RunBranch(runID)) {
		t.Fatal("dry-run 不应删除分支")
	}
	if _, err := os.Lstat(ManifestPath(dir)); err != nil {
		t.Fatalf("dry-run 不应删除清单: %v", err)
	}
}

func TestKeepsUnmarkedSymlinkInvalidAndYoung(t *testing.T) {
	root := t.TempDir()
	// 1) 无清单目录：不删
	unmarked := filepath.Join(root, "not-ours")
	if err := os.MkdirAll(unmarked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmarked, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2) 无效清单（损坏 JSON）
	invalid := filepath.Join(root, "brokenrun")
	if err := os.MkdirAll(invalid, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ManifestPath(invalid), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3) 清单 run_id 与目录名不一致
	mismatch := filepath.Join(root, "mismatchrun")
	if err := os.MkdirAll(mismatch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(mismatch, Manifest{RunID: "otherrun", Kind: KindPlain}); err != nil {
		t.Fatal(err)
	}
	// 4) 保留窗口内的年轻副本：不动
	young := filepath.Join(root, "youngrun")
	if err := os.MkdirAll(young, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(young, Manifest{RunID: "youngrun", Kind: KindPlain}); err != nil {
		t.Fatal(err)
	}
	// 5) symlink 候选：不跟随
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "precious.txt"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linkrun")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ManifestPath(link), []byte(`{"schema":1,"created_by":"superade-daemon","run_id":"linkrun","kind":"plain","created_at":"2000-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: DefaultRetention})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Failed != 0 || rep.Reclaimed != 0 {
		t.Fatalf("应全部保留: %+v", rep)
	}
	if rep.KeptYoung != 1 {
		t.Fatalf("年轻副本应计入 KeptYoung: %+v", rep)
	}
	if rep.KeptInvalid != 2 {
		t.Fatalf("无效清单应计 2（损坏+run_id 不一致）: %+v", rep)
	}
	if rep.KeptUnmarked < 2 { // not-ours + linkrun
		t.Fatalf("无清单/symlink 候选应计入 KeptUnmarked: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(unmarked, "keep.txt")); err != nil {
		t.Fatal("无清单目录被动过")
	}
	if _, err := os.Stat(filepath.Join(outside, "precious.txt")); err != nil {
		t.Fatal("symlink 指向的外部目录被动过")
	}
	for _, d := range []string{invalid, mismatch, young, link} {
		if _, err := os.Lstat(d); err != nil {
			t.Fatalf("%s 不应被删: %v", d, err)
		}
	}
}

func TestActiveAndLeaseAndRetentionGateReclaim(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	// active：本进程占用 → 保留并续租
	activeDir := filepath.Join(root, "activerun")
	if err := os.MkdirAll(activeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(activeDir, Manifest{RunID: "activerun", Kind: KindPlain, CreatedAt: now.Add(-30 * DefaultRetention)}); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-30 * DefaultRetention)
	_ = os.Chtimes(activeDir, old, old)
	// leased：租约未过期（另一活着的 daemon）→ 保留
	leasedDir := filepath.Join(root, "leasedrun")
	if err := os.MkdirAll(leasedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(leasedDir, Manifest{RunID: "leasedrun", Kind: KindPlain, CreatedAt: old, LeaseUntil: now.Add(10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(leasedDir, old, old)

	rep, err := Pass(Options{
		Root: root, Now: func() time.Time { return now }, Retention: DefaultRetention,
		Active:             func(id string) bool { return id == "activerun" },
		RefreshActiveLease: true, LeaseTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.KeptActive != 1 || rep.KeptLeased != 1 || rep.Reclaimed != 0 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	m, err := ReadManifest(activeDir)
	if err != nil || m == nil {
		t.Fatalf("active 清单应仍可读: %v", err)
	}
	if !m.LeaseUntil.After(now) || m.LeaseUntil.Sub(now) > 6*time.Minute {
		t.Fatalf("active 应被续租 5 分钟，实际 lease=%v", m.LeaseUntil)
	}
	if _, err := os.Lstat(leasedDir); err != nil {
		t.Fatal("租约未过期的副本不应被删")
	}
}

func TestCrashedOrphanReclaimedAfterLeaseExpiry(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	dir := filepath.Join(root, "crashedrun")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 崩溃现场：租约过期、无占用回调、活动时间早于保留窗口。
	if err := WriteManifest(dir, Manifest{
		RunID: "crashedrun", Kind: KindPlain,
		CreatedAt: now.Add(-2 * DefaultRetention), LeaseUntil: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * DefaultRetention)
	_ = os.Chtimes(dir, old, old)

	rep, err := Pass(Options{Root: root, Now: func() time.Time { return now }, Retention: DefaultRetention})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Dirs != 1 || rep.Failed != 0 {
		t.Fatalf("孤儿应被回收: %+v", rep)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("孤儿目录应被删除")
	}
}

func TestManifestOnlyPrunesRegistration(t *testing.T) {
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNORPHANREG00000000000C"
	dir := makeWorkcopy(t, root, repo, runID)
	// 模拟目录被外部删掉但注册还在（悬挂注册）。
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if got := worktreeList(t, repo); len(got) != 2 {
		t.Fatalf("前置：注册应仍在，实际 %v", got)
	}

	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: 0})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if got := worktreeList(t, repo); len(got) != 1 {
		t.Fatalf("悬挂注册应被 prune 掉: %v", got)
	}
	if branchExists(t, repo, RunBranch(runID)) {
		t.Fatal("残留的临时分支也应被删除")
	}
	if _, err := os.Lstat(ManifestPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("残留清单应被删除: %v", err)
	}
}

func TestPassCleansStaleManifestOnly(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "ghostrun")
	// 只有清单，目录从没建过（或已删）。
	if err := os.WriteFile(ManifestPath(dir), []byte(`{"schema":1,"created_by":"superade-daemon","run_id":"ghostrun","kind":"plain","created_at":"2000-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: time.Nanosecond})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if _, err := os.Lstat(ManifestPath(dir)); !os.IsNotExist(err) {
		t.Fatal("过期残留清单应被清掉")
	}
}

func TestPartitionLayoutAndWorkspaceMismatch(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "wsA")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(wsDir, "partrun")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(dir, Manifest{RunID: "partrun", WorkspaceID: "wsA", Kind: KindPlain, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(wsDir, "badwsrun")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(bad, Manifest{RunID: "badwsrun", WorkspaceID: "wsB", Kind: KindPlain, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: time.Minute})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.KeptInvalid != 1 {
		t.Fatalf("分区布局应回收 1、workspace 不一致保留 1: %+v", rep)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("分区内到期副本应被回收")
	}
	if _, err := os.Lstat(bad); err != nil {
		t.Fatalf("workspace 不一致的副本不应被删: %v", err)
	}
}

func TestValidateRootRejectsDangerousRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("无法取主目录")
	}
	repo := newRepo(t)
	cases := []struct {
		name string
		root string
	}{
		{"empty", ""},
		{"blank", "   "},
		{"fs-root", string(filepath.Separator)},
		{"home", home},
		{"repo-checkout", repo},
	}
	for _, tc := range cases {
		if _, err := Pass(Options{Root: tc.root}); err == nil {
			t.Fatalf("%s: 根 %q 应被拒绝", tc.name, tc.root)
		}
	}
	// MISON-40 F2：守卫必须跑在 symlink 解析之后——指向 $HOME / 仓库根的 symlink 不能绕过。
	linkDir := t.TempDir()
	homeLink := filepath.Join(linkDir, "home-link")
	if err := os.Symlink(home, homeLink); err != nil {
		t.Skipf("建 symlink 失败: %v", err)
	}
	if got, err := ValidateRoot(homeLink); err == nil {
		t.Fatalf("指向主目录的 symlink 应被拒绝，实际返回 %q", got)
	}
	repoLink := filepath.Join(linkDir, "repo-link")
	if err := os.Symlink(repo, repoLink); err != nil {
		t.Skipf("建 symlink 失败: %v", err)
	}
	if got, err := ValidateRoot(repoLink); err == nil {
		t.Fatalf("指向 git 检出的 symlink 应被拒绝，实际返回 %q", got)
	}
	// 不存在的根 = 空报告，不报错（没有可回收的东西）。
	rep, err := Pass(Options{Root: filepath.Join(t.TempDir(), "not-created-yet")})
	if err != nil || rep.Scanned != 0 {
		t.Fatalf("不存在的根应返回空报告: rep=%+v err=%v", rep, err)
	}
}

func TestReleaseImmediateAndIdempotent(t *testing.T) {
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNRELEASE0000000000000D"
	dir := makeWorkcopy(t, root, repo, runID)

	// 越界：根外路径拒绝。
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Release(ReleaseOptions{Root: root, Dir: outside}); err == nil {
		t.Fatal("根外路径应被拒绝")
	}
	// 无清单目录拒绝回收。
	unmarked := filepath.Join(root, "unmarkeddir")
	if err := os.MkdirAll(unmarked, 0o755); err != nil {
		t.Fatal(err)
	}
	act, err := Release(ReleaseOptions{Root: root, Dir: unmarked})
	if err != nil || act.Decision != "keep_unmarked" {
		t.Fatalf("无清单目录应拒绝回收: act=%+v err=%v", act, err)
	}
	if _, serr := os.Lstat(unmarked); serr != nil {
		t.Fatal("无清单目录不应被删")
	}

	// 正常终态即时回收（不等保留窗口/租约）。
	act, err = Release(ReleaseOptions{Root: root, Dir: dir})
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if act.Decision != "reclaim" || act.Kind != KindWorktree {
		t.Fatalf("act = %+v", act)
	}
	if _, serr := os.Lstat(dir); !os.IsNotExist(serr) {
		t.Fatal("目录应被删除")
	}
	if branchExists(t, repo, RunBranch(runID)) {
		t.Fatal("分支应被删除")
	}
	if got := worktreeList(t, repo); len(got) != 1 {
		t.Fatalf("注册表应干净: %v", got)
	}
	// 第二次调用：幂等 noop。
	act, err = Release(ReleaseOptions{Root: root, Dir: dir})
	if err != nil || act.Decision != "noop" {
		t.Fatalf("二次 Release 应幂等 noop: act=%+v err=%v", act, err)
	}
}

func TestReleaseRefusesTargetOutsideRootAfterSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 根下同名路径是指向根外的 symlink，旁边放合法清单。
	runID := "01RUNSYMLINK0000000000000E"
	link := filepath.Join(root, runID)
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(Manifest{Schema: manifestSchema, CreatedBy: createdBy, RunID: runID, Kind: KindPlain, CreatedAt: time.Now().Add(-time.Hour)})
	if err := os.WriteFile(ManifestPath(link), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Pass：symlink 候选不跟随。
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: time.Nanosecond})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 0 {
		t.Fatalf("symlink 候选不应被回收: %+v", rep)
	}
	// Release：目标必须解析后仍在根下；symlink 指向根外 → 直接拒绝（错误或 keep_unmarked 都算拒绝）。
	act, err := Release(ReleaseOptions{Root: root, Dir: link})
	if err == nil && act.Decision == "reclaim" {
		t.Fatalf("symlink 目标不应被当作目录回收: act=%+v", act)
	}
	if _, serr := os.Stat(filepath.Join(outside, "keep.txt")); serr != nil {
		t.Fatal("根外内容不应被动")
	}
}

func TestPlainManifestStillReclaimsWorktreeViaGitFile(t *testing.T) {
	// 崩溃窗口：worktree 建好了、清单升级写失败（kind 仍是 plain、无 repo_dir）。
	// 回收必须能从目录自己的 .git 指针找到主仓，不留悬挂注册。
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNGITFILE0000000000000F"
	dir := filepath.Join(root, runID)
	branch := RunBranch(runID)
	gitCmd(t, repo, "worktree", "add", "-B", branch, dir, "HEAD")
	if err := os.WriteFile(ManifestPath(dir), []byte(
		`{"schema":1,"created_by":"superade-daemon","run_id":"`+runID+`","kind":"plain","created_at":"2000-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: time.Nanosecond})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Worktrees != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if got := worktreeList(t, repo); len(got) != 1 {
		t.Fatalf("注册表应干净: %v", got)
	}
	// plain 清单没记分支，但 worktree 形态副本的分支名可由 run 标识推出（superade/run/<runID>），
	// 不残留孤儿分支。
	if branchExists(t, repo, branch) {
		t.Fatalf("孤儿分支 %s 应被回收", branch)
	}
}

func TestCloneAndPlainKindsReclaimed(t *testing.T) {
	root := t.TempDir()
	cloneDir := filepath.Join(root, "clonerun")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * DefaultRetention)
	_ = os.Chtimes(cloneDir, old, old)
	if err := WriteManifest(cloneDir, Manifest{RunID: "clonerun", Kind: KindClone, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: DefaultRetention})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.Reclaimed != 1 || rep.Dirs != 1 || rep.Failed != 0 {
		t.Fatalf("clone 目录应被回收: %+v", rep)
	}
	if _, err := os.Lstat(cloneDir); !os.IsNotExist(err) {
		t.Fatal("clone 目录应被删除")
	}
}

func TestRunBranchNaming(t *testing.T) {
	if got := RunBranch("abc123"); got != "superade/run/abc123" {
		t.Fatalf("RunBranch = %q", got)
	}
	if validRunID("../escape") || validRunID("") || validRunID("a/b") || !validRunID("01ABC_def-9") {
		t.Fatal("validRunID 判定不对")
	}
}

func TestRemoveCreatedUnitBoundaries(t *testing.T) {
	root := t.TempDir()
	// 不存在的目录：幂等成功。
	if err := RemoveCreatedUnit(root, "wsA", "notyet"); err != nil {
		t.Fatalf("不存在的单元应幂等: %v", err)
	}
	// 非法键拒绝（防路径逃逸）。
	if err := RemoveCreatedUnit(root, "../up", "run1"); err == nil {
		t.Fatal("非法分区键应被拒绝")
	}
	if err := RemoveCreatedUnit(root, "wsA", "a/b"); err == nil {
		t.Fatal("含分隔符的 run 标识应被拒绝")
	}
	// 空目录 + 空分区：一并清掉（分区只在空时删）。
	dir := filepath.Join(root, "wsA", "run1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "wsA", "run1"); err != nil {
		t.Fatalf("RemoveCreatedUnit: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("单元目录应被删")
	}
	if _, err := os.Lstat(filepath.Join(root, "wsA")); !os.IsNotExist(err) {
		t.Fatal("空分区目录应被删")
	}

	// MISON-40 F1：非空、无归属清单的既有目录 = 可能是崩溃留下的现场，必须拒绝递归删。
	foreign := filepath.Join(root, "wsF", "runf")
	if err := os.MkdirAll(filepath.Join(foreign, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "nested", "precious.txt"), []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "wsF", "runf"); err == nil {
		t.Fatal("非空且无清单的既有目录必须拒绝递归删除")
	}
	if _, err := os.Stat(filepath.Join(foreign, "nested", "precious.txt")); err != nil {
		t.Fatalf("被拒的目录内容必须完好: %v", err)
	}

	// 非空、但带本 run 的合法清单 = 本 daemon 的半成品，可以清。
	own := filepath.Join(root, "wsO", "runo")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "half-clone.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(own, Manifest{RunID: "runo", WorkspaceID: "wsO", Kind: KindPlain}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "wsO", "runo"); err != nil {
		t.Fatalf("带本 run 清单的半成品应可清理: %v", err)
	}
	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Fatal("半成品目录应被删")
	}
	if _, err := os.Lstat(ManifestPath(own)); !os.IsNotExist(err) {
		t.Fatal("半成品残留的清单也应被清掉")
	}

	// 清单指向别的 run（run_id 与目录名不符 = 无效清单）：拒绝且不碰内容。
	mismatch := filepath.Join(root, "wsM", "runm")
	if err := os.MkdirAll(mismatch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mismatch, "keep.txt"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ManifestPath(mismatch),
		[]byte(`{"schema":1,"created_by":"superade-daemon","run_id":"otherrun","kind":"plain","created_at":"2000-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "wsM", "runm"); err == nil {
		t.Fatal("归属清单不符的目录必须拒绝删除")
	}
	if _, err := os.Stat(filepath.Join(mismatch, "keep.txt")); err != nil {
		t.Fatalf("清单不符时内容必须完好: %v", err)
	}

	// symlink 只删链接本身，不跟随。
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "wsB"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "wsB", "run2")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "wsB", "run2"); err != nil {
		t.Fatalf("RemoveCreatedUnit(symlink): %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("symlink 本身应被删")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Fatal("symlink 指向的外部目录不应被动")
	}
	// 平铺布局（partition 为空）。
	flat := filepath.Join(root, "runflat")
	if err := os.MkdirAll(flat, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCreatedUnit(root, "", "runflat"); err != nil {
		t.Fatalf("RemoveCreatedUnit(flat): %v", err)
	}
	if _, err := os.Lstat(flat); !os.IsNotExist(err) {
		t.Fatal("平铺单元目录应被删")
	}
}

// TestReclaimRemovesEmptyPartition 钉住 MISON-40 F4 的残账口径：分区里最后一个副本被收掉后，
// 空的 Root/<ws> 目录也一起清掉（只删空目录），否则巡检完仍留一堆空壳。
func TestReclaimRemovesEmptyPartition(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "wsZ")
	dir := filepath.Join(wsDir, "zrun")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(dir, Manifest{RunID: "zrun", WorkspaceID: "wsZ", Kind: KindPlain, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: time.Minute})
	if err != nil || rep.Reclaimed != 1 || rep.Failed != 0 {
		t.Fatalf("Pass: rep=%+v err=%v", rep, err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("副本应被回收")
	}
	if _, err := os.Lstat(wsDir); !os.IsNotExist(err) {
		t.Fatalf("空分区目录应随之清掉: %v", err)
	}
	if _, err := os.Lstat(root); err != nil {
		t.Fatalf("GC 根本身绝不能被删: %v", err)
	}
}

// TestRetainLeaseKeepsParkedCopy 钉住 MISON-40 F3：blocked/断线退出的副本，保留窗口从
// 「进入保留状态」起算——即使 created_at 与 mtime 都远早于窗口、且保留窗口被配成 0（即收），
// 续期后的租约也要挡住这一轮巡检。
func TestRetainLeaseKeepsParkedCopy(t *testing.T) {
	root := t.TempDir()
	repo := newRepo(t)
	runID := "01RUNPARKED0000000000000E"
	dir := makeWorkcopy(t, root, repo, runID) // CreatedAt/mtime 已做旧到窗口之外

	applied, err := RetainLease(RetainLeaseOptions{Root: root, Dir: dir, Window: 30 * time.Minute})
	if err != nil || !applied {
		t.Fatalf("RetainLease: applied=%v err=%v", applied, err)
	}
	m, rerr := ReadManifest(dir)
	if rerr != nil || m == nil || m.LeaseUntil.IsZero() {
		t.Fatalf("续期后应有租约: m=%v err=%v", m, rerr)
	}
	if !m.LeaseUntil.After(time.Now().UTC()) {
		t.Fatalf("租约应在未来: %s", m.LeaseUntil)
	}
	// 保留窗口 = 0（租约过期即收）：租约未到期仍不得回收。
	rep, err := Pass(Options{Root: root, Now: time.Now, Retention: 0})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.KeptLeased != 1 || rep.Reclaimed != 0 {
		t.Fatalf("保留现场的副本不应被收: %+v", rep)
	}
	// 租约过期后（模拟时间前进）才回收。
	rep, err = Pass(Options{Root: root, Now: func() time.Time { return time.Now().Add(time.Hour) }, Retention: 0})
	if err != nil {
		t.Fatalf("Pass(过期后): %v", err)
	}
	if rep.Reclaimed != 1 {
		t.Fatalf("租约到期后应被回收: %+v", rep)
	}
	// window <= 0 显式报错（不静默按立即回收处理）。
	if _, err := RetainLease(RetainLeaseOptions{Root: root, Dir: dir, Window: 0}); err == nil {
		t.Fatal("窗口 <=0 应报错")
	}
	// 没有清单的目录：不动、applied=false。
	empty := filepath.Join(root, "01RUNNOMARK0000000000000F")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	applied, err = RetainLease(RetainLeaseOptions{Root: root, Dir: empty, Window: time.Minute})
	if err != nil || applied {
		t.Fatalf("无清单目录不应被续期: applied=%v err=%v", applied, err)
	}
}

// TestActiveLeaseRefreshDoesNotShortenRetainedLease 钉住 MISON-54 F6：run 非终态退出时
// retainWorkcopy 已把租约推到「此刻 + 保留窗口」，但退出与 finished 置位/摘出占用表之间，
// 同一轮 gcPass 的 active 快照仍可能含它（daemon 侧 defer 顺序）——占用中续租不得把这
// 刚承诺的保留窗口改短成 now+3×GCInterval。续租单调后两条路径都安全：既有租约更长就保留原值，
// 更短才延长到 now+TTL。
func TestActiveLeaseRefreshDoesNotShortenRetainedLease(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	runID := "01RUNRETAINED00000000F6"
	dir := filepath.Join(root, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-48 * time.Hour)
	if err := WriteManifest(dir, Manifest{RunID: runID, Kind: KindPlain, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, old, old)

	// 非终态退出 → 保留窗口从此刻起算（24h）。
	applied, err := RetainLease(RetainLeaseOptions{
		Root: root, Dir: dir, Window: 24 * time.Hour, Now: func() time.Time { return now },
	})
	if err != nil || !applied {
		t.Fatalf("RetainLease: applied=%v err=%v", applied, err)
	}
	// 紧接一轮 active 续租，TTL 90m 远短于保留窗口：修前会把 lease_until 覆写成 now+90m。
	rep, err := Pass(Options{
		Root: root, Now: func() time.Time { return now }, Retention: DefaultRetention,
		Active:             func(id string) bool { return id == runID },
		RefreshActiveLease: true, LeaseTTL: 90 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if rep.KeptActive != 1 || rep.KeptLeased != 0 || rep.Reclaimed != 0 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	m, err := ReadManifest(dir)
	if err != nil || m == nil {
		t.Fatalf("读清单: m=%v err=%v", m, err)
	}
	if want := now.Add(24 * time.Hour); !m.LeaseUntil.Equal(want) {
		t.Fatalf("active 续租不应改短保留租约：got %s want %s", m.LeaseUntil.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if len(rep.Actions) != 1 || rep.Actions[0].Decision != "keep_active" || !strings.Contains(rep.Actions[0].Reason, "不改短") {
		t.Fatalf("应记 keep_active 并说明保留了更长租约: %+v", rep.Actions)
	}

	// 既有租约比本轮 TTL 短 → 照常延长（单调不等于停止续租）。
	m.LeaseUntil = now.Add(10 * time.Minute)
	if err := WriteManifest(dir, *m); err != nil {
		t.Fatal(err)
	}
	if _, err := Pass(Options{
		Root: root, Now: func() time.Time { return now }, Retention: DefaultRetention,
		Active:             func(id string) bool { return id == runID },
		RefreshActiveLease: true, LeaseTTL: 90 * time.Minute,
	}); err != nil {
		t.Fatalf("Pass(短租约): %v", err)
	}
	m2, err := ReadManifest(dir)
	if err != nil || m2 == nil {
		t.Fatalf("读清单: m=%v err=%v", m2, err)
	}
	if want := now.Add(90 * time.Minute); !m2.LeaseUntil.Equal(want) {
		t.Fatalf("既有租约更短时应续到 now+TTL：got %s want %s", m2.LeaseUntil.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}
