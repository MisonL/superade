package desktop

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeShell 是窗口壳 stub（降级路径按 issue 要求必须可注入测）。
type fakeShell struct {
	avail  bool
	reason string
	name   string
	showOK bool
	runErr error

	showCalled string
	runCalled  bool
}

func (f *fakeShell) Name() string { return nonEmpty(f.name, "fake") }

func (f *fakeShell) Available() (bool, string) { return f.avail, f.reason }

func (f *fakeShell) Show(_ context.Context, uri string) error {
	f.showCalled = uri
	if !f.showOK {
		return errors.New("fake show failed")
	}
	return nil
}

func (f *fakeShell) Run(context.Context) error {
	f.runCalled = true
	return f.runErr
}

func TestDetectWebview(t *testing.T) {
	if st := DetectWebview(nil); st.Available || st.Shell != "none" {
		t.Errorf("nil shell 应判不可用: %+v", st)
	}
	sh := &fakeShell{avail: false, reason: "缺 WebKitGTK"}
	if st := DetectWebview(sh); st.Available || st.Reason != "缺 WebKitGTK" {
		t.Errorf("stub 不可用原因应透传: %+v", st)
	}
	sh2 := &fakeShell{avail: true, name: "mygo"}
	if st := DetectWebview(sh2); !st.Available || st.Shell != "mygo" {
		t.Errorf("可用绑定: %+v", st)
	}
}

func TestDecideFrontendMatrix(t *testing.T) {
	wvOK := WebviewStatus{Available: true, Shell: "mygo"}
	wvNo := WebviewStatus{Available: false, Shell: "none", Reason: "未编译 WebView 绑定"}
	brOK := BrowserStatus{Available: true, Launcher: "xdg-open"}
	brNo := BrowserStatus{Available: false, Reason: "未找到 xdg-open"}

	cases := []struct {
		name     string
		pref     string
		wv       WebviewStatus
		br       BrowserStatus
		wantKind string
		wantCode string
		notice   string
	}{
		{"auto 有 webview", FrontendAuto, wvOK, brOK, FrontendWebview, "", ""},
		{"auto 降级浏览器", FrontendAuto, wvNo, brOK, FrontendBrowser, "", "未编译 WebView 绑定"},
		{"auto 两路皆无", FrontendAuto, wvNo, brNo, "", "desktop_no_frontend", ""},
		{"显式 webview 可用", FrontendWebview, wvOK, brNo, FrontendWebview, "", ""},
		{"显式 webview 不可用即报错", FrontendWebview, wvNo, brOK, "", "webview_unavailable", ""},
		{"显式 browser 可用", FrontendBrowser, wvOK, brOK, FrontendBrowser, "", ""},
		{"显式 browser 不可用即报错", FrontendBrowser, wvOK, brNo, "", "browser_unavailable", ""},
		{"空 pref 视同 auto", "", wvOK, brOK, FrontendWebview, "", ""},
		{"非法 pref", "turbo", wvOK, brOK, "", "invalid_frontend", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, err := DecideFrontend(c.pref, c.wv, c.br)
			if c.wantCode != "" {
				var ge *GuideError
				if !errors.As(err, &ge) || ge.Code != c.wantCode {
					t.Fatalf("期望错误 %s，得到 %v", c.wantCode, err)
				}
				// 错误必须带恢复指引（不静默）。
				if ge.Recover == "" {
					t.Errorf("GuideError 缺 Recover: %+v", ge)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外错误: %v", err)
			}
			if dec.Kind != c.wantKind {
				t.Fatalf("kind=%s want %s", dec.Kind, c.wantKind)
			}
			if c.notice != "" && !strings.Contains(dec.Notice, c.notice) {
				t.Errorf("降级 notice 应含原因 %q，得到 %q", c.notice, dec.Notice)
			}
			if c.notice == "" && dec.Notice != "" {
				t.Errorf("无降级时不应有 notice: %q", dec.Notice)
			}
		})
	}
}

// 默认构建（无 superade_mygo tag）的 boundShell 必须报告不可用并给出
// 构建指引——CI 上验证的就是这条降级链路。
func TestBoundShellDefaultIsStub(t *testing.T) {
	sh := boundShell()
	if sh.Name() != "none" {
		t.Skip("本测试针对默认（无 tag）构建；当前为 mygo 绑定构建")
	}
	ok, reason := sh.Available()
	if ok {
		t.Fatal("默认构建不应报告 WebView 可用")
	}
	if !strings.Contains(reason, "superade_mygo") {
		t.Errorf("stub 原因应指向构建 tag 说明: %q", reason)
	}
	dec, err := DecideFrontend(FrontendAuto, DetectWebview(sh), BrowserStatus{Available: true, Launcher: "open"})
	if err != nil || dec.Kind != FrontendBrowser {
		t.Fatalf("默认构建 auto 决策应降级浏览器: %+v %v", dec, err)
	}
}
