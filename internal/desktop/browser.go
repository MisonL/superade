package desktop

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
)

// browserCommand 返回各平台「用系统默认浏览器打开 URL」的命令。
// 只允许 http/https——防止把 file:、javascript: 之类交出去。
func browserCommand(goos, uri string, lookPath func(string) (string, error)) (name string, args []string, err error) {
	if verr := validateHTTPLocation(uri); verr != nil {
		return "", nil, fmt.Errorf("拒绝打开非 http/https 地址: %w", verr)
	}
	switch goos {
	case "darwin":
		name, args = "open", []string{uri}
	case "windows":
		// rundll32 url.dll,FileProtocolHandler 是 Windows 打开默认关联程序的
		// 经典入口（比 shell: 语法更可控）。
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", uri}
	case "linux":
		name, args = "xdg-open", []string{uri}
	default:
		return "", nil, fmt.Errorf("暂不支持桌面降级打开器的平台: %s", goos)
	}
	p, err := lookPath(name)
	if err != nil || p == "" {
		return "", nil, fmt.Errorf("未找到系统浏览器打开器 %s（PATH 中不可用）", name)
	}
	return p, args, nil
}

// DetectBrowser 探测系统默认浏览器能否拉起。Linux 无图形会话时直接判
// 不可用——xdg-open 在没 DISPLAY/WAYLAND 的机器上只会失败。
func DetectBrowser(goos string, env Env, lookPath func(string) (string, error)) BrowserStatus {
	if goos == "linux" && env != nil && env.Get("DISPLAY") == "" && env.Get("WAYLAND_DISPLAY") == "" {
		return BrowserStatus{Available: false, Reason: "无图形会话（DISPLAY/WAYLAND_DISPLAY 均为空），浏览器路径不可用"}
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	name, _, err := browserCommand(goos, DefaultUIURL, lookPath)
	if err != nil {
		return BrowserStatus{Available: false, Reason: err.Error()}
	}
	return BrowserStatus{Available: true, Launcher: filepath.Base(name)}
}

// OpenInSystemBrowser 以系统默认浏览器打开 uri。run 注入点让降级路径
// 在 CI 可测（不起真浏览器）。
func OpenInSystemBrowser(ctx context.Context, goos, uri string,
	lookPath func(string) (string, error),
	run func(ctx context.Context, name string, args ...string) error,
) error {
	if run == nil {
		run = defaultRun
	}
	// MISON-37：cmd/desktop 的 openBrowser 以 (nil, nil) 走真实拉起路径——
	// lookPath 必须与 DetectBrowser 一样缺省到 exec.LookPath，否则 browserCommand
	// 会对 nil 函数求值 panic（e2e 注入桩 lookPath 时从未暴露）。
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	name, args, err := browserCommand(goos, uri, lookPath)
	if err != nil {
		return err
	}
	return run(ctx, name, args...)
}

func defaultRun(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Run()
}
