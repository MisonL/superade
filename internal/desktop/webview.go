package desktop

import (
	"context"
	"fmt"
)

// 前端承载方式。
const (
	FrontendAuto    = "auto"
	FrontendWebview = "webview"
	FrontendBrowser = "browser"
)

// Shell 是原生窗口壳的适配层接口（ADR-001「适配层预留退路」）。
// 绑定实现按平台 build tag 隔离：默认构建为未绑定桩（shell_stub.go，
// Available=false 并说明原因），`-tags superade_mygo` 构建挂 MyGo 系统
// WebView（shell_mygo.go）。Run 必须在主 goroutine 调用——cmd/desktop 的
// 编排流程保证这一点；测试注入 fake Shell，不触真实窗口。
type Shell interface {
	// Name 是绑定名（"none" / "mygo"），进 doctor 输出。
	Name() string
	// Available 报告窗口壳此刻能否真开窗口；false 时 reason 说明原因。
	Available() (available bool, reason string)
	// Show 预约/创建一个承载 uri 的窗口；与 Run 分离，允许先起服务再开窗。
	Show(ctx context.Context, uri string) error
	// Run 阻塞运行窗口事件循环，直到全部窗口关闭、ctx 取消或出错。
	Run(ctx context.Context) error
}

// WebviewStatus 是系统 WebView 探测结果。
type WebviewStatus struct {
	Available bool   `json:"available"`
	Shell     string `json:"shell"`
	Reason    string `json:"reason,omitempty"`
}

// DetectWebview 通过绑定的 Shell 探测 WebView 可用性。探测本身出错按
// 不可用处理并保留原因——降级路径永远要能走通。
func DetectWebview(sh Shell) WebviewStatus {
	if sh == nil {
		return WebviewStatus{Available: false, Shell: "none", Reason: "未绑定窗口壳实现"}
	}
	ok, reason := sh.Available()
	return WebviewStatus{Available: ok, Shell: sh.Name(), Reason: reason}
}

// BrowserStatus 是「系统默认浏览器可被命令行拉起」的探测结果。
type BrowserStatus struct {
	Available bool   `json:"available"`
	Launcher  string `json:"launcher,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// Decision 是前端承载的最终判定。
type Decision struct {
	Kind   string `json:"kind"`
	Notice string `json:"notice,omitempty"`
}

// DecideFrontend 纯决策函数（降级路径的可测核心，stub 注入即钉死行为）：
//
//	--frontend webview：WebView 不可用即报错——显式指定不静默换路。
//	--frontend browser：浏览器打开器不可用即报错。
//	auto：WebView 可用走 WebView；否则浏览器（附降级原因）；两者皆无
//	      报 desktop_no_frontend，消息带手动打开 URL 的指引，绝不白屏卡死。
func DecideFrontend(pref string, wv WebviewStatus, br BrowserStatus) (Decision, error) {
	switch pref {
	case FrontendWebview:
		if !wv.Available {
			return Decision{}, &GuideError{
				Code:    "webview_unavailable",
				Message: fmt.Sprintf("系统 WebView 不可用: %s", nonEmpty(wv.Reason, "未给出原因")),
				Recover: "改用 --frontend browser 走系统浏览器；或确认当前二进制以 -tags superade_mygo 构建且系统具备 WebView 运行时（macOS WKWebView / Linux WebKitGTK+图形会话 / Windows WebView2）",
			}
		}
		return Decision{Kind: FrontendWebview}, nil
	case FrontendBrowser:
		if !br.Available {
			return Decision{}, &GuideError{
				Code:    "browser_unavailable",
				Message: fmt.Sprintf("系统浏览器打开器不可用: %s", nonEmpty(br.Reason, "未给出原因")),
				Recover: "手动在浏览器打开 Web UI 地址（见 --ui-url / SUPERADE_DESKTOP_UI_URL）；或安装 xdg-open（Linux 桌面）",
			}
		}
		return Decision{Kind: FrontendBrowser}, nil
	case FrontendAuto, "":
		if wv.Available {
			return Decision{Kind: FrontendWebview}, nil
		}
		if br.Available {
			return Decision{
				Kind:   FrontendBrowser,
				Notice: fmt.Sprintf("系统 WebView 不可用（%s），已降级为系统默认浏览器打开", nonEmpty(wv.Reason, "未给出原因")),
			}, nil
		}
		return Decision{}, &GuideError{
			Code: "desktop_no_frontend",
			Message: fmt.Sprintf("WebView 与系统浏览器均不可用（webview: %s；browser: %s）",
				nonEmpty(wv.Reason, "未给出原因"), nonEmpty(br.Reason, "未给出原因")),
			Recover: "本机服务已就绪；请在有浏览器的设备手动访问 Web UI（server 地址见输出），或在桌面环境重跑 superade-desktop run",
		}
	default:
		return Decision{}, &GuideError{
			Code:    "invalid_frontend",
			Message: fmt.Sprintf("--frontend 取值非法: %q", pref),
			Recover: "可用值 auto|webview|browser",
		}
	}
}

// GuideError 是带恢复指引的结构化错误（对齐 CLI 的 code/message/recover 约定）。
type GuideError struct {
	Code    string
	Message string
	Recover string
}

func (e *GuideError) Error() string { return e.Code + ": " + e.Message }

func nonEmpty(v, def string) string {
	if v != "" {
		return v
	}
	return def
}
