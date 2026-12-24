package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

var errNotFound = errors.New("not found")

func baseDoctorOptions(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()
	return Options{
		DataDir:        dir,
		LogsDir:        dir + "/logs",
		LockPath:       dir + "/desktop.lock",
		StatePath:      dir + "/runtime.json",
		AgentTokenFile: dir + "/agent-token",
		KeyFile:        dir + "/keys.json",
		ServerBin:      "/opt/bin/server",
		DaemonBin:      "/opt/bin/daemon",
		HTTPAddr:       DefaultHTTPAddr,
		BaseURL:        "http://127.0.0.1:8080",
		DaemonWSURL:    "ws://127.0.0.1:8080/api/v1/daemon/ws",
		UIURL:          DefaultUIURL,
		DatabaseURL:    "postgres://u:p@localhost:5432/db?sslmode=disable",
		Frontend:       FrontendAuto,
	}
}

func checkByName(rep DoctorReport, name string) (Check, bool) {
	for _, c := range rep.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

func TestDoctorGreen(t *testing.T) {
	o := baseDoctorOptions(t)
	sh := &fakeShell{avail: true, name: "mygo"}
	rep := RunDoctor(context.Background(), o, DoctorDeps{
		Env:   mapEnv{"SUPERADE_AGENT_TOKEN": "tok-pass-test"},
		Shell: sh,
		Probe: func(context.Context, string) (int, error) { return 200, nil },
		GOOS:  "linux",
		LookPath: func(n string) (string, error) {
			if n == "xdg-open" {
				return "/usr/bin/xdg-open", nil
			}
			return "", errNotFound
		},
		Alive: func(int) bool { return false },
	})
	if !rep.OK {
		t.Fatalf("期望全绿，checks=%+v", rep.Checks)
	}
	if rep.Frontend != FrontendWebview {
		t.Errorf("决策应 webview，得到 %s", rep.Frontend)
	}
	for _, name := range []string{"server_bin", "daemon_bin", "data_dir", "instance", "database", "server", "ui", "webview", "frontend"} {
		if _, ok := checkByName(rep, name); !ok {
			t.Errorf("缺少检查项 %s", name)
		}
	}
	// DSN 绝不回显原文。
	if db, _ := checkByName(rep, "database"); strings.Contains(db.Detail, "u:p@") {
		t.Errorf("database 检查不应回显 DSN: %q", db.Detail)
	}
	raw, err := json.Marshal(rep)
	if err != nil || !strings.Contains(string(raw), `"checks"`) {
		t.Errorf("报告应可 JSON 输出: %v", err)
	}
}

func TestDoctorServerDownAndBrowserFallback(t *testing.T) {
	o := baseDoctorOptions(t)
	sh := &fakeShell{avail: false, reason: "未编译 WebView 绑定"}
	rep := RunDoctor(context.Background(), o, DoctorDeps{
		Env:      mapEnv{},
		Shell:    sh,
		Probe:    func(_ context.Context, url string) (int, error) { return 0, errNotFound },
		GOOS:     "darwin",
		LookPath: func(string) (string, error) { return "/usr/bin/open", nil },
		Alive:    func(int) bool { return false },
	})
	if rep.OK {
		t.Error("server 不可达应判不通过")
	}
	if c, _ := checkByName(rep, "server"); c.Status != CheckFail || !strings.Contains(c.Recover, "superade-desktop run") {
		t.Errorf("server 检查: %+v", c)
	}
	if c, _ := checkByName(rep, "frontend"); c.Status != CheckPass || !strings.Contains(c.Detail, FrontendBrowser) {
		t.Errorf("webview 不可用时应给出浏览器降级决策: %+v", c)
	}
	if c, _ := checkByName(rep, "webview"); c.Status != CheckInfo {
		t.Errorf("webview 不可用应记 info 而非 fail: %+v", c)
	}
}

func TestDoctorInstanceRunningIsInfo(t *testing.T) {
	o := baseDoctorOptions(t)
	lk, err := AcquireInstanceLock(o.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	if err := WriteRuntimeState(o.StatePath, RuntimeState{DesktopPID: 4242, ServerPID: 4243}); err != nil {
		t.Fatal(err)
	}
	rep := RunDoctor(context.Background(), o, DoctorDeps{
		Env:   mapEnv{},
		Shell: &fakeShell{avail: true, name: "mygo"},
		Probe: func(context.Context, string) (int, error) { return 200, nil },
		GOOS:  "darwin",
		LookPath: func(string) (string, error) {
			return "", errNotFound
		},
		Alive: func(pid int) bool { return pid == 4242 },
	})
	c, ok := checkByName(rep, "instance")
	if !ok || c.Status != CheckInfo || !strings.Contains(c.Detail, "4242") {
		t.Fatalf("实例运行时应报 info 并带 pid: %+v ok=%v", c, ok)
	}
}

func TestDoctorNoFrontendFails(t *testing.T) {
	o := baseDoctorOptions(t)
	rep := RunDoctor(context.Background(), o, DoctorDeps{
		Env:   mapEnv{},
		Shell: &fakeShell{avail: false, reason: "无绑定"},
		Probe: func(context.Context, string) (int, error) { return 200, nil },
		GOOS:  "linux", // 无 DISPLAY
		LookPath: func(string) (string, error) {
			return "", errNotFound
		},
		Alive: func(int) bool { return false },
	})
	if rep.OK {
		t.Error("两条 UI 路都不通应判不通过")
	}
	if c, _ := checkByName(rep, "frontend"); c.Status != CheckFail || !strings.Contains(c.Recover, "superade-desktop run") {
		t.Errorf("frontend 检查应带恢复指引: %+v", c)
	}
}
