//go:build superade_mygo

package desktop

import (
	"context"
	"fmt"

	"github.com/egoist/mygo"
)

// boundShell 是 MyGo 绑定（ADR-001 桌面=MyGo：Go 原生单小二进制 + 系统
// WebView：macOS WKWebView / Linux WebKitGTK / Windows WebView2）。
// 纯 Go 无 cgo，交叉编译只过编译门、CI 不跑 GUI；运行期若系统 WebView
// 不可用（如无 WebKitGTK 的无头 Linux），Available 报 false，auto 决策
// 自动落回系统浏览器降级路径。
func boundShell() Shell { return mygoShell{} }

type mygoShell struct{}

func (mygoShell) Name() string { return "mygo" }

func (mygoShell) Available() (bool, string) {
	// WebViewAvailable 在应用循环启动前探测；个别平台缺库时可能直接抛错，
	// 这里兜住并当作不可用处理——降级路径永远要能走通。
	ok := safeWebViewAvailable()
	if ok {
		return true, ""
	}
	return false, "系统 WebView 运行时不可用（macOS 需 WKWebView；Linux 需 WebKitGTK 与图形会话；Windows 需 WebView2 运行时）"
}

func safeWebViewAvailable() (available bool) {
	defer func() {
		if r := recover(); r != nil {
			available = false
		}
	}()
	return mygo.WebViewAvailable()
}

func (mygoShell) Show(ctx context.Context, uri string) error {
	if err := validateHTTPLocation(uri); err != nil {
		return fmt.Errorf("桌面窗口地址非法: %w", err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	mygo.App.SetName("SuperADE Desktop")
	// 窗口创建必须在应用 ready 之后；WhenReady 允许在 Run 前登记。
	mygo.App.WhenReady(func() {
		mygo.NewWindow(mygo.WindowOptions{
			Title:  "SuperADE",
			URL:    uri,
			Width:  1280,
			Height: 800,
		})
	})
	return nil
}

// Run 阻塞运行窗口事件循环，必须由主 goroutine 调用（cmd/desktop 保证）。
// 全部窗口关闭即返回；ctx 取消映射为 App.Quit。
func (mygoShell) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	done := make(chan struct{})
	off := mygo.App.OnWillQuit(func(*mygo.QuitEvent) {})
	go func() {
		select {
		case <-ctx.Done():
			mygo.App.Quit()
		case <-done:
		}
	}()
	err := mygo.App.Run()
	close(done)
	off()
	return err
}
