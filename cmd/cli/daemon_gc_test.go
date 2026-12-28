package main

// MISON-40 CLI 契约测试（无需 PostgreSQL）：`superade daemon gc`
// 默认 dry-run 只列清单、--apply 才真删、缺 workdir 拒绝、危险根拒绝、无主目录不删、
// 失败动作可见（部分失败 → error 包络 + 非 0 退出）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/daemon/gc"
)

func seedOldWorkcopy(t *testing.T, root, runID string) string {
	t.Helper()
	dir := filepath.Join(root, runID)
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := gc.WriteManifest(dir, gc.Manifest{RunID: runID, Kind: gc.KindPlain, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDaemonGCDryRunThenApply(t *testing.T) {
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_WORKDIR", "")
	root := t.TempDir()
	dir := seedOldWorkcopy(t, root, "01RUNCLIGC000000000000000A")

	code, stdout, _ := cliRun(t, "daemon", "gc", "--workdir", root)
	if code != exitOK {
		t.Fatalf("dry-run 退出码 %d, stdout=%s", code, stdout)
	}
	data := parseOK(t, stdout)
	if data["dry_run"] != true {
		t.Fatalf("缺省应为 dry-run: %v", data)
	}
	if got := data["reclaimed"]; got != float64(1) {
		t.Fatalf("dry-run 应计划回收 1: %v", got)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("dry-run 不该删除目录: %v", err)
	}

	code, stdout, _ = cliRun(t, "daemon", "gc", "--workdir", root, "--apply")
	if code != exitOK {
		t.Fatalf("apply 退出码 %d, stdout=%s", code, stdout)
	}
	data = parseOK(t, stdout)
	if data["dry_run"] != false || data["reclaimed"] != float64(1) {
		t.Fatalf("apply 结果不符: %v", data)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("apply 后目录应被删除")
	}
	// 再跑一轮：无事可做（清单也清了）。
	code, stdout, _ = cliRun(t, "daemon", "gc", "--workdir", root, "--apply")
	if code != exitOK {
		t.Fatalf("空转退出码 %d: %s", code, stdout)
	}
}

func TestDaemonGCRequiresWorkdir(t *testing.T) {
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_WORKDIR", "")
	code, stdout, _ := cliRun(t, "daemon", "gc")
	if code != exitUsage {
		t.Fatalf("缺 --workdir 应 2 退出: %d %s", code, stdout)
	}
	if !strings.Contains(stdout, "missing_workdir") {
		t.Fatalf("应报 missing_workdir: %s", stdout)
	}
}

func TestDaemonGCRejectsDangerousRoot(t *testing.T) {
	home := t.TempDir()
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_WORKDIR", "")
	t.Setenv("HOME", home)
	code, stdout, _ := cliRun(t, "daemon", "gc", "--workdir", home)
	if code != exitFailure {
		t.Fatalf("主目录当根应失败退出: %d", code)
	}
	if !strings.Contains(stdout, "gc_root_rejected") {
		t.Fatalf("应报 gc_root_rejected: %s", stdout)
	}
	code, stdout, _ = cliRun(t, "daemon", "gc", "--workdir", string(filepath.Separator))
	if code != exitFailure || !strings.Contains(stdout, "gc_root_rejected") {
		t.Fatalf("文件系统根应被拒绝: %d %s", code, stdout)
	}
}

func TestDaemonGCLeavesUnmarkedDirs(t *testing.T) {
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_WORKDIR", "")
	root := t.TempDir()
	unmarked := filepath.Join(root, "somebody-elses")
	if err := os.MkdirAll(unmarked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmarked, "keep.txt"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := cliRun(t, "daemon", "gc", "--workdir", root, "--apply", "--retention", "1ms")
	if code != exitOK {
		t.Fatalf("退出码 %d: %s", code, stdout)
	}
	data := parseOK(t, stdout)
	if data["kept_unmarked"] != float64(1) || data["reclaimed"] != float64(0) {
		t.Fatalf("无主目录只列不删: %v", data)
	}
	if _, err := os.Stat(filepath.Join(unmarked, "keep.txt")); err != nil {
		t.Fatal("无主目录内容不应被动")
	}
}
