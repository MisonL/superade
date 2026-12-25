package desktop

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func stubLook(found map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if p, ok := found[name]; ok {
			return p, nil
		}
		return "", os.ErrNotExist
	}
}

func TestBrowserCommandPerPlatform(t *testing.T) {
	lp := stubLook(map[string]string{
		"open":     "/usr/bin/open",
		"xdg-open": "/usr/bin/xdg-open",
		"rundll32": `C:\Windows\System32\rundll32.exe`,
	})
	cases := []struct {
		goos      string
		wantName  string
		wantArgs0 string
	}{
		{"darwin", "/usr/bin/open", "http://127.0.0.1:3000"},
		{"linux", "/usr/bin/xdg-open", "http://127.0.0.1:3000"},
		{"windows", `C:\Windows\System32\rundll32.exe`, "url.dll,FileProtocolHandler"},
	}
	for _, c := range cases {
		name, args, err := browserCommand(c.goos, "http://127.0.0.1:3000", lp)
		if err != nil {
			t.Errorf("%s: %v", c.goos, err)
			continue
		}
		if name != c.wantName || len(args) == 0 || args[0] != c.wantArgs0 {
			t.Errorf("%s: 得到 %s %v", c.goos, name, args)
		}
	}
	if _, _, err := browserCommand("plan9", "http://x.example", lp); err == nil {
		t.Error("未知平台应显式报错")
	}
}

func TestBrowserCommandRejectsNonHTTP(t *testing.T) {
	lp := stubLook(map[string]string{"open": "/usr/bin/open"})
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "/etc/hosts"} {
		if _, _, err := browserCommand("darwin", bad, lp); err == nil {
			t.Errorf("应拒绝非 http/https 地址: %s", bad)
		}
	}
}

func TestOpenInSystemBrowserInjectsRunner(t *testing.T) {
	var gotName string
	var gotArgs []string
	err := OpenInSystemBrowser(context.Background(), "darwin", "http://127.0.0.1:3000",
		stubLook(map[string]string{"open": "/usr/bin/open"}),
		func(_ context.Context, name string, args ...string) error {
			gotName, gotArgs = name, args
			return nil
		})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if gotName != "/usr/bin/open" || len(gotArgs) != 1 || gotArgs[0] != "http://127.0.0.1:3000" {
		t.Errorf("拉起参数: %s %v", gotName, gotArgs)
	}
	// 打开器缺失时报错清晰、可定位。
	err = OpenInSystemBrowser(context.Background(), "linux", "http://127.0.0.1:3000",
		stubLook(nil), func(context.Context, string, ...string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "xdg-open") {
		t.Errorf("应指出缺 xdg-open: %v", err)
	}
	// run 的错误如实上抛，不吞。
	sentinel := errors.New("spawn failed")
	err = OpenInSystemBrowser(context.Background(), "darwin", "http://127.0.0.1:3000",
		stubLook(map[string]string{"open": "/usr/bin/open"}),
		func(context.Context, string, ...string) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Errorf("run 错误应上抛: %v", err)
	}
}

func TestDetectBrowserHeadlessLinux(t *testing.T) {
	lp := stubLook(map[string]string{"xdg-open": "/usr/bin/xdg-open"})
	st := DetectBrowser("linux", mapEnv{}, lp)
	if st.Available {
		t.Fatal("无 DISPLAY/WAYLAND 的 Linux 应判浏览器路径不可用")
	}
	if !strings.Contains(st.Reason, "图形会话") {
		t.Errorf("原因应说明无图形会话: %q", st.Reason)
	}
	st2 := DetectBrowser("linux", mapEnv{"DISPLAY": ":0"}, lp)
	if !st2.Available || st2.Launcher != "xdg-open" {
		t.Errorf("有图形会话应可用: %+v", st2)
	}
}

// TestOpenInSystemBrowserNilLookPathNoPanic 钉死 MISON-37 发现的缺陷：
// cmd/desktop 生产路径以 (lookPath=nil, run=nil) 调用，修复前 browserCommand 会对
// nil 函数求值 panic（降级路径必炸）。run 仍注入桩避免真开浏览器：行为只允许
// "找到打开器并拉起" 或 "如实报未找到" 两种，绝不允许 panic。
func TestOpenInSystemBrowserNilLookPathNoPanic(t *testing.T) {
	called := false
	err := OpenInSystemBrowser(context.Background(), "darwin", DefaultUIURL, nil,
		func(_ context.Context, name string, _ ...string) error {
			called = true
			if name == "" {
				t.Error("lookPath 缺省后应给出可执行路径")
			}
			return nil
		})
	if err != nil && !strings.Contains(err.Error(), "open") {
		t.Fatalf("未找到打开器的错误应点名命令: %v", err)
	}
	if err == nil && !called {
		t.Fatal("无错误时 run 必须被调用")
	}
}
