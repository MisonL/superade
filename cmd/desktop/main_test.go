package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superade/superade/internal/desktop"
)

type fakeOrch struct {
	startErr error
	started  atomic.Int32
	stopped  atomic.Int32
	dec      desktop.Decision
	decErr   error
	shell    desktop.Shell
	uiURL    string
}

func (f *fakeOrch) Start(ctx context.Context) error {
	f.started.Add(1)
	return f.startErr
}

func (f *fakeOrch) Stop(ctx context.Context) error {
	f.stopped.Add(1)
	return nil
}

func (f *fakeOrch) Decide() (desktop.Decision, error) { return f.dec, f.decErr }
func (f *fakeOrch) Shell() desktop.Shell              { return f.shell }
func (f *fakeOrch) UIURL() string                     { return f.uiURL }
func (f *fakeOrch) States() []desktop.ProcState       { return nil }

// fakeShellStub 是 cmd 层的窗口壳 stub（issue 要求降级决策可注入测）。
type fakeShellStub struct {
	avail      bool
	reason     string
	showOK     bool
	runErr     error
	showCalled atomic.Value
	runCalled  atomic.Bool
}

func (f *fakeShellStub) Name() string { return "fake" }

func (f *fakeShellStub) Available() (bool, string) { return f.avail, f.reason }

func (f *fakeShellStub) Show(ctx context.Context, uri string) error {
	f.showCalled.Store(uri)
	if !f.showOK {
		return errors.New("fake show failed")
	}
	return nil
}

func (f *fakeShellStub) Run(ctx context.Context) error {
	f.runCalled.Store(true)
	return f.runErr
}

func testImpl(t *testing.T, orch *fakeOrch) (*impl, *bytes.Buffer, *bytes.Buffer, *atomic.Int32) {
	t.Helper()
	out, errBuf := &bytes.Buffer{}, &bytes.Buffer{}
	browserCalls := &atomic.Int32{}
	i := &impl{
		resolve: func(env desktop.Env, f desktop.Flags, d desktop.ResolveDeps) (desktop.Options, error) {
			if f.Frontend == "turbo" {
				return desktop.Options{}, errors.New("--frontend 只能是 auto|webview|browser")
			}
			return desktop.Options{
				BaseURL:  "http://127.0.0.1:8080",
				DataDir:  t.TempDir(),
				UIURL:    "http://127.0.0.1:3000",
				Frontend: desktop.FrontendAuto,
			}, nil
		},
		newOrch: func(o desktop.Options, deps desktop.Deps) orchestratorAPI { return orch },
		doctor: func(ctx context.Context, o desktop.Options, d desktop.DoctorDeps) desktop.DoctorReport {
			return desktop.DoctorReport{OK: true, Checks: []desktop.Check{{Name: "server", Status: "pass"}}}
		},
		openBrowser: func(ctx context.Context, uri string) error {
			browserCalls.Add(1)
			if uri != "http://127.0.0.1:3000" {
				return errors.New("bad uri " + uri)
			}
			return nil
		},
		stdout: out,
		stderr: errBuf,
	}
	return i, out, errBuf, browserCalls
}

func TestDispatchBasics(t *testing.T) {
	orch := &fakeOrch{}
	i, out, _, _ := testImpl(t, orch)
	if got := runMain(context.Background(), []string{"bogus"}, *i); got != exitUsage {
		t.Errorf("未知命令: %d", got)
	}
	if got := runMain(context.Background(), nil, *i); got != exitUsage {
		t.Errorf("无参数: %d", got)
	}
	if got := runMain(context.Background(), []string{"help"}, *i); got != exitOK {
		t.Errorf("help: %d", got)
	}
	if !strings.Contains(out.String(), "superade-desktop") {
		t.Error("help 应输出 usage")
	}
	if got := runMain(context.Background(), []string{"version"}, *i); got != exitOK {
		t.Errorf("version: %d", got)
	}
	if got := runMain(context.Background(), []string{"run", "--frontend", "turbo"}, *i); got != exitUsage {
		t.Errorf("非法 frontend 应 2: %d", got)
	}
	if got := runMain(context.Background(), []string{"run", "extra"}, *i); got != exitUsage {
		t.Errorf("多余位置参数应 2: %d", got)
	}
}

func TestRunBrowserFallbackFlow(t *testing.T) {
	shell := &fakeShellStub{avail: false, reason: "无绑定"}
	orch := &fakeOrch{
		dec:   desktop.Decision{Kind: desktop.FrontendBrowser, Notice: "WebView 不可用，降级"},
		shell: shell,
		uiURL: "http://127.0.0.1:3000",
	}
	i, _, errBuf, browserCalls := testImpl(t, orch)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runMain(ctx, []string{"run"}, *i) }()

	waitFor(t, func() bool { return browserCalls.Load() >= 1 })
	errs := errBuf.String()
	if strings.Contains(errs, "正在打开桌面窗口") {
		t.Error("browser 决策不应走窗口路径")
	}
	if !strings.Contains(errs, "降级提示") {
		t.Errorf("应打印降级提示: %s", errs)
	}
	if orch.started.Load() != 1 {
		t.Error("应已启动编排")
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("退出码 %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run 未随 ctx 取消退出")
	}
	if orch.stopped.Load() != 1 {
		t.Errorf("退出时应停止编排，stopped=%d", orch.stopped.Load())
	}
}

func TestRunWebviewWindowCloseStopsServices(t *testing.T) {
	shell := &fakeShellStub{avail: true, showOK: true}
	orch := &fakeOrch{
		dec:   desktop.Decision{Kind: desktop.FrontendWebview},
		shell: shell,
		uiURL: "http://127.0.0.1:3000",
	}
	i, _, errBuf, browserCalls := testImpl(t, orch)
	if code := runMain(context.Background(), []string{"run"}, *i); code != exitOK {
		t.Fatalf("窗口正常关闭路径退出码 %d（输出 %s）", code, errBuf.String())
	}
	if got, _ := shell.showCalled.Load().(string); got != "http://127.0.0.1:3000" || !shell.runCalled.Load() {
		t.Errorf("应走窗口路径: show=%v run=%v", shell.showCalled.Load(), shell.runCalled.Load())
	}
	if browserCalls.Load() != 0 {
		t.Error("webview 成功路径不应再开浏览器")
	}
	if orch.stopped.Load() != 1 {
		t.Error("窗口关闭后应停止本机服务")
	}
}

func TestRunWebviewLoopErrorFallsBackToBrowser(t *testing.T) {
	shell := &fakeShellStub{avail: true, showOK: true, runErr: errors.New("boom")}
	orch := &fakeOrch{dec: desktop.Decision{Kind: desktop.FrontendWebview}, shell: shell, uiURL: "http://127.0.0.1:3000"}
	i, _, errBuf, browserCalls := testImpl(t, orch)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runMain(ctx, []string{"run"}, *i) }()
	waitFor(t, func() bool { return browserCalls.Load() >= 1 })
	if !strings.Contains(errBuf.String(), "降级为系统浏览器") {
		t.Errorf("窗口循环失败应显式提示降级: %s", errBuf.String())
	}
	cancel()
	if code := <-done; code != exitOK {
		t.Fatalf("退出码 %d", code)
	}
}

func TestRunShowErrorFallsBackToBrowser(t *testing.T) {
	shell := &fakeShellStub{avail: true, showOK: false}
	orch := &fakeOrch{dec: desktop.Decision{Kind: desktop.FrontendWebview}, shell: shell, uiURL: "http://127.0.0.1:3000"}
	i, _, errBuf, browserCalls := testImpl(t, orch)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runMain(ctx, []string{"run"}, *i) }()
	waitFor(t, func() bool { return browserCalls.Load() >= 1 })
	if !strings.Contains(errBuf.String(), "打开桌面窗口失败") {
		t.Errorf("Show 失败应提示后降级: %s", errBuf.String())
	}
	cancel()
	<-done
}

func TestRunNoFrontendGuidesAndStops(t *testing.T) {
	orch := &fakeOrch{decErr: &desktop.GuideError{Code: "desktop_no_frontend", Message: "两路皆无", Recover: "手动访问"}}
	i, _, errBuf, browserCalls := testImpl(t, orch)
	if code := runMain(context.Background(), []string{"run"}, *i); code != exitFailed {
		t.Fatalf("退出码 %d", code)
	}
	got := errBuf.String()
	if !strings.Contains(got, "desktop_no_frontend") || !strings.Contains(got, "手动访问") {
		t.Errorf("应输出错误码与恢复指引: %s", got)
	}
	if browserCalls.Load() != 0 {
		t.Error("无可用前端不应尝试拉起浏览器")
	}
	if orch.stopped.Load() != 1 {
		t.Error("指引后应停掉半启动服务，不留前台挂死")
	}
}

func TestRunStartErrorExits(t *testing.T) {
	orch := &fakeOrch{startErr: errors.New("缺 server 可执行文件")}
	i, _, errBuf, _ := testImpl(t, orch)
	if code := runMain(context.Background(), []string{"run"}, *i); code != exitFailed {
		t.Fatalf("退出码 %d", code)
	}
	if !strings.Contains(errBuf.String(), "缺 server 可执行文件") {
		t.Errorf("启动错误应可见: %s", errBuf.String())
	}
}

func TestDoctorCommand(t *testing.T) {
	orch := &fakeOrch{}
	i, out, _, _ := testImpl(t, orch)
	if code := runMain(context.Background(), []string{"doctor"}, *i); code != exitOK {
		t.Fatalf("doctor 退出码 %d", code)
	}
	var rep map[string]any
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("doctor 默认应输出合法 JSON: %v (%s)", err, out.String())
	}
	if rep["ok"] != true {
		t.Errorf("报告: %v", rep)
	}
	if code := runMain(context.Background(), []string{"doctor", "--output", "yaml"}, *i); code != exitUsage {
		t.Errorf("非法 output 应 2: %d", code)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("条件未在期限内满足")
}
