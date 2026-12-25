package desktop

// MISON-37（M3-H）桌面冒烟：headless 降级链的组件级串门。
// cmd/desktop 的流程测试注入的是假编排器/假 opener；这里补上真实组件串起来的一段：
//
//	真实 Resolve（flag/env/默认值）→ 真实 Orchestrator.Start（fake 子进程 + 健康探测）
//	→ 真实 Decide（未绑定窗口壳判定 WebView 不可用 + 有图形会话时 xdg-open 可见）
//	→ 降级决策与提示语（Notice 非空）→ 真实 OpenInSystemBrowser 按平台命令拉起
//	（注入 run 捕获 argv）→ Stop 优雅收尾、锁释放。
//
// 覆盖 issue 验收「检测失败→系统浏览器指引」；GUI 手工清单仍按 README 走人眼确认。

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMison37HeadlessFallbackChain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 真实配置解析：flag 显式给数据目录与二进制，env 给数据库串。
	env := mapEnv{
		"SUPERADE_DATABASE_URL": "postgres://postgres@localhost:5432/superade?sslmode=disable",
		"DISPLAY":               ":0", // 有图形会话（无图形分支见 browser_test 的 TestDetectBrowserHeadlessLinux）
	}
	opts, err := Resolve(env, Flags{
		DataDir:   dir,
		UIURL:     "http://127.0.0.1:3000",
		Frontend:  FrontendAuto,
		ServerBin: filepath.Join(dir, "fake-server"),
		DaemonBin: filepath.Join(dir, "fake-daemon"),
	}, DefaultResolveDeps())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if opts.UIURL != "http://127.0.0.1:3000" || opts.Frontend != FrontendAuto {
		t.Fatalf("解析结果错: %+v", opts)
	}
	if opts.ServerBin == "" {
		t.Fatal("flag 显式给的 server 二进制应被解析")
	}

	rec := newRecorder()
	deps := okDeps(t, rec)
	deps.Env = env
	deps.GOOS = "linux"
	// 未绑定窗口壳（默认构建形态）→ WebView 判定不可用。
	deps.Shell = &fakeShell{avail: false, reason: "默认二进制未带 superade_mygo 绑定"}
	// xdg-open 在 PATH 中可见 → 浏览器降级路可走。
	deps.LookPath = func(name string) (string, error) {
		if name == "xdg-open" {
			return "/usr/bin/xdg-open", nil
		}
		return "", os.ErrNotExist
	}
	deps.Out = &bytes.Buffer{}

	oc := NewOrchestrator(opts, deps)
	if err := oc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 真实检测 + 判定：webview 不可用、浏览器可用 → browser + 可见降级提示。
	dec, derr := oc.Decide()
	if derr != nil {
		t.Fatalf("Decide: %v", derr)
	}
	if dec.Kind != FrontendBrowser || dec.Notice == "" {
		t.Fatalf("应给出带提示语的浏览器降级: %+v", dec)
	}
	if !strings.Contains(dec.Notice, "降级") {
		t.Fatalf("提示语应说明降级: %q", dec.Notice)
	}

	// 真实 OpenInSystemBrowser：按 linux 形状拉起 xdg-open，argv 指向 UI 地址。
	var gotName string
	var gotArgs []string
	err = OpenInSystemBrowser(ctx, "linux", oc.UIURL(), deps.LookPath,
		func(_ context.Context, name string, args ...string) error {
			gotName, gotArgs = name, args
			return nil
		})
	if err != nil {
		t.Fatalf("OpenInSystemBrowser: %v", err)
	}
	if gotName != "/usr/bin/xdg-open" || len(gotArgs) != 1 || gotArgs[0] != opts.UIURL {
		t.Fatalf("浏览器拉起命令错: %s %v", gotName, gotArgs)
	}

	// 收尾：监管进程停止、单实例锁释放后同参数可再起（不留挂死现场）。
	sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
	defer scancel()
	if err := oc.Stop(sctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if p := rec.get("server"); p == nil || p.stopped != 1 {
		t.Fatalf("server 应被优雅停止: %+v", p)
	}
	// 锁文件可常驻磁盘（flock 语义），可重取性由第二个编排器 Start 证明。
	oc2 := NewOrchestrator(opts, deps)
	if err := oc2.Start(ctx); err != nil {
		t.Fatalf("重启应成功: %v", err)
	}
	if err := oc2.Stop(sctx); err != nil {
		t.Fatalf("Stop2: %v", err)
	}
}
