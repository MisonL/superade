package daemon

// MISON-43 投递步骤的单元用例：交接文件按外部输入处置——有界、白名单、symlink
// 拒绝、坏文件可见跳过；push 的"无远端"与"推送失败"分开（前者是代码不出本机
// 的正常形态，不是故障）。

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func newTestClient(t *testing.T) *Client {
	t.Helper()
	return &Client{log: log.New(os.Stderr, "test-daemon: ", 0)}
}

func writeDir(t *testing.T, workdir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(workdir, ".superade"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestReadPRReport(t *testing.T) {
	t.Run("无文件 = 未找到，静默跳过（REST 路径仍可用）", func(t *testing.T) {
		wd := t.TempDir()
		_, found, err := readPRReport(wd)
		if found || err != nil {
			t.Fatalf("found=%v err=%v", found, err)
		}
	})
	t.Run("合法交接", func(t *testing.T) {
		wd := t.TempDir()
		writeDir(t, wd)
		body := `{"url":"https://gitlab.corp/g/p/-/merge_requests/3","head_sha":"AABBCCDDEEFF00","number":3,"provider":"gitlab","repo":"g/p"}`
		if err := os.WriteFile(filepath.Join(wd, ".superade", "pr.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, found, err := readPRReport(wd)
		if err != nil || !found {
			t.Fatalf("found=%v err=%v", found, err)
		}
		if rep.Number != 3 || rep.HeadSHA != "aabbccddeeff00" {
			t.Fatalf("解析结果不符: %+v", rep)
		}
	})
	t.Run("未知字段拒绝（防自报状态混进交接面）", func(t *testing.T) {
		wd := t.TempDir()
		writeDir(t, wd)
		body := `{"url":"https://gitlab.corp/g/p/-/merge_requests/3","head_sha":"aabbccddee00","merged":true}`
		if err := os.WriteFile(filepath.Join(wd, ".superade", "pr.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, found, err := readPRReport(wd); !found || err == nil {
			t.Fatalf("应报错，found=%v err=%v", found, err)
		}
	})
	t.Run("坏值逐个点名", func(t *testing.T) {
		cases := map[string]string{
			"url 非 http": `{"url":"ftp://x/y","head_sha":"aabbccddee00"}`,
			"url 缺失":     `{"head_sha":"aabbccddee00"}`,
			"head 非十六进制": `{"url":"https://x/y/merge_requests/1","head_sha":"zzz"}`,
			"head 过短":    `{"url":"https://x/y/merge_requests/1","head_sha":"abc12"}`,
			"number 负数":  `{"url":"https://x/y/merge_requests/1","head_sha":"aabbccddee00","number":-2}`,
			"不是 JSON":    `oops`,
			"顶层不是对象":     `["https://x/y/merge_requests/1"]`,
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				wd := t.TempDir()
				writeDir(t, wd)
				if err := os.WriteFile(filepath.Join(wd, ".superade", "pr.json"), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, found, err := readPRReport(wd); !found || err == nil {
					t.Fatalf("应拒绝: found=%v err=%v", found, err)
				}
			})
		}
	})
	t.Run("超大文件拒绝", func(t *testing.T) {
		wd := t.TempDir()
		writeDir(t, wd)
		body := `{"url":"https://x/y/merge_requests/1","head_sha":"aabbccddee00","title":"` +
			strings.Repeat("t", prReportMaxBytes) + `"}`
		if err := os.WriteFile(filepath.Join(wd, ".superade", "pr.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, found, err := readPRReport(wd); !found || err == nil {
			t.Fatalf("超上限应拒: found=%v err=%v", found, err)
		}
	})
	t.Run("symlink 拒绝（目录与文件）", func(t *testing.T) {
		wd := t.TempDir()
		outside := t.TempDir()
		body := `{"url":"https://x/y/merge_requests/1","head_sha":"aabbccddee00"}`
		if err := os.WriteFile(filepath.Join(outside, "evil.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(wd, ".superade")); err != nil {
			t.Skipf("symlink 不可用: %v", err)
		}
		if _, found, err := readPRReport(wd); !found || err == nil {
			t.Fatalf("symlink 目录应拒: found=%v err=%v", found, err)
		}

		wd2 := t.TempDir()
		writeDir(t, wd2)
		if err := os.Symlink(filepath.Join(outside, "evil.json"), filepath.Join(wd2, ".superade", "pr.json")); err != nil {
			t.Skipf("symlink 不可用: %v", err)
		}
		if _, found, err := readPRReport(wd2); !found || err == nil {
			t.Fatalf("symlink 文件应拒: found=%v err=%v", found, err)
		}
	})
}

func TestPushRunBranch(t *testing.T) {
	mkGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Run("无远端 = errNoRemote（正常形态不是故障）", func(t *testing.T) {
		wd := t.TempDir()
		mkGit(t, wd, "init", "-q")
		if err := os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		mkGit(t, wd, "add", ".")
		mkGit(t, wd, "commit", "-q", "-m", "init")
		c := newTestClient(t)
		if _, err := c.pushRunBranch(context.Background(), wd, "superade/run/x"); !errors.Is(err, errNoRemote) {
			t.Fatalf("应 errNoRemote，实际 %v", err)
		}
	})
	t.Run("推 run 分支到远端", func(t *testing.T) {
		bare := t.TempDir()
		mkGit(t, bare, "init", "-q", "--bare")
		wd := t.TempDir()
		mkGit(t, wd, "init", "-q")
		if err := os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		mkGit(t, wd, "add", ".")
		mkGit(t, wd, "commit", "-q", "-m", "work")
		mkGit(t, wd, "remote", "add", "origin", bare)
		c := newTestClient(t)
		if _, err := c.pushRunBranch(context.Background(), wd, "superade/run/abc"); err != nil {
			t.Fatalf("push: %v", err)
		}
		out := mkGit(t, wd, "ls-remote", "--heads", bare, "refs/heads/superade/run/abc")
		if !strings.Contains(out, "superade/run/abc") {
			t.Fatalf("远端应有 run 分支: %q", out)
		}
	})
}

func TestPRReportValidateShape(t *testing.T) {
	// 大小写不敏感是刻意的：validate() 统一折叠小写后入库，daemon 不做二次收紧。
	for _, ok := range []string{"aabbccddee00", "AABBCCDDEE00", "abc1234", strings.Repeat("f", 64)} {
		if !isSHALike(ok) {
			t.Fatalf("合法 sha 被拒: %q", ok)
		}
	}
	for _, bad := range []string{"", "  ", "abc123", "zzzzzzz", strings.Repeat("f", 65)} {
		if isSHALike(bad) {
			t.Fatalf("非法 sha 应拒: %q", bad)
		}
	}
	if err := parseHTTPURL("https://a/b"); err != nil {
		t.Fatalf("合法 url 被拒: %v", err)
	}
	for _, bad := range []string{"", "  ", "ftp://a/b", "https://", "not a url"} {
		if err := parseHTTPURL(bad); err == nil {
			t.Fatalf("非法 url 应拒: %q", bad)
		}
	}
}
