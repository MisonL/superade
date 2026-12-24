package desktop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// Check 对齐 `superade doctor` 的输出形状（name/status/detail/recover），
// 桌面 doctor 在其上追加端口/进程态/WebView 可用性自检。
type Check struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
	Recover string `json:"recover,omitempty"`
}

// 检查状态。
const (
	CheckPass = "pass"
	CheckFail = "fail"
	CheckInfo = "info"
)

// DoctorReport 是桌面自检的结构化结果。
type DoctorReport struct {
	OK       bool    `json:"ok"`
	DataDir  string  `json:"data_dir"`
	BaseURL  string  `json:"base_url"`
	UIURL    string  `json:"ui_url"`
	Frontend string  `json:"frontend_decision,omitempty"`
	Checks   []Check `json:"checks"`
}

// DoctorDeps 注入探测点；零值字段走默认实现。
type DoctorDeps struct {
	Env      Env
	Shell    Shell
	Probe    func(ctx context.Context, url string) (int, error)
	GOOS     string
	LookPath func(string) (string, error)
	Alive    func(pid int) bool
}

// RunDoctor 桌面自检：配套二进制、数据目录、单实例/进程态、数据库配置、
// server 端口健康、Web UI 可达、WebView 可用性与前端决策。
// 任一 fail 即 OK=false（调用方映射退出码）。
func RunDoctor(ctx context.Context, o Options, d DoctorDeps) DoctorReport {
	if d.Env == nil {
		d.Env = OSEnv{}
	}
	if d.Shell == nil {
		d.Shell = boundShell()
	}
	if d.Probe == nil {
		d.Probe = HTTPStatusProbe
	}
	if d.GOOS == "" {
		d.GOOS = currentGOOS()
	}
	if d.LookPath == nil {
		d.LookPath = defaultLookPath
	}
	if d.Alive == nil {
		d.Alive = processAlive
	}
	rep := DoctorReport{DataDir: o.DataDir, BaseURL: o.BaseURL, UIURL: o.UIURL, OK: true}
	add := func(c Check) {
		rep.Checks = append(rep.Checks, c)
		if c.Status == CheckFail {
			rep.OK = false
		}
	}

	// --- 配套二进制
	if o.ServerBin != "" {
		add(Check{Name: "server_bin", Status: CheckPass, Detail: o.ServerBin})
	} else {
		add(Check{Name: "server_bin", Status: CheckFail,
			Detail:  "未找到 server 可执行文件",
			Recover: "make build 产出 bin/server；或 --server-bin / SUPERADE_DESKTOP_SERVER_BIN 显式指定"})
	}
	// daemon 二进制只在有 token 时是硬依赖；否则 info 提示即可。
	token, tokenErr := AgentToken(d.Env, o)
	switch {
	case o.DaemonBin != "":
		add(Check{Name: "daemon_bin", Status: CheckPass, Detail: o.DaemonBin})
	case tokenErr != nil:
		add(Check{Name: "daemon_bin", Status: CheckFail, Detail: tokenErr.Error()})
	case token == "":
		add(Check{Name: "daemon_bin", Status: CheckInfo,
			Detail:  "未找到 daemon 可执行文件（当前无 agent token，embedded daemon 本就未启用）",
			Recover: "要用 embedded daemon 时 make build 并配 SUPERADE_AGENT_TOKEN 或数据目录 agent-token 文件"})
	default:
		add(Check{Name: "daemon_bin", Status: CheckFail,
			Detail:  "已配置 agent token 但未找到 daemon 可执行文件",
			Recover: "make build 产出 bin/daemon；或 --daemon-bin / SUPERADE_DESKTOP_DAEMON_BIN 显式指定"})
	}

	// --- 数据目录
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		add(Check{Name: "data_dir", Status: CheckFail, Detail: err.Error()})
	} else {
		add(Check{Name: "data_dir", Status: CheckPass, Detail: o.DataDir})
	}

	// --- 单实例 / 进程态
	lk, lockErr := AcquireInstanceLock(o.LockPath)
	if lockErr != nil && errors.Is(lockErr, ErrInstanceRunning) {
		st, rerr := ReadRuntimeState(o.StatePath)
		detail := "桌面实例正在运行"
		if rerr == nil && st.DesktopPID > 0 {
			detail = fmt.Sprintf("桌面实例正在运行（desktop pid=%d, server pid=%d）", st.DesktopPID, st.ServerPID)
		}
		add(Check{Name: "instance", Status: CheckInfo, Detail: detail})
	} else if lockErr != nil {
		add(Check{Name: "instance", Status: CheckFail, Detail: lockErr.Error()})
	} else {
		_ = lk.Release()
		add(Check{Name: "instance", Status: CheckPass, Detail: "无运行中的桌面实例"})
	}

	// --- 数据库配置（只判配置存在，绝不回显 DSN 原文）
	if o.DatabaseURL == "" {
		add(Check{Name: "database", Status: CheckFail,
			Detail:  "SUPERADE_DATABASE_URL 未配置",
			Recover: "先起 PostgreSQL（README 快速开始有 docker 命令）并 export SUPERADE_DATABASE_URL=..."})
	} else {
		add(Check{Name: "database", Status: CheckPass, Detail: "SUPERADE_DATABASE_URL 已配置"})
	}

	// --- server 端口健康
	status, err := d.Probe(ctx, o.BaseURL+"/healthz")
	switch {
	case err != nil:
		add(Check{Name: "server", Status: CheckFail,
			Detail:  fmt.Sprintf("%s 不可达: %v", o.BaseURL, err),
			Recover: "superade-desktop run 拉起本机服务，或确认 SUPERADE_HTTP_ADDR 与实际端口一致"})
	case status >= 500:
		add(Check{Name: "server", Status: CheckFail,
			Detail:  fmt.Sprintf("healthz 返回 %d", status),
			Recover: "多半是数据库未就绪——看数据目录 logs/server.log"})
	default:
		add(Check{Name: "server", Status: CheckPass, Detail: fmt.Sprintf("healthz %d", status)})
	}

	// --- Web UI 可达
	status, err = d.Probe(ctx, o.UIURL)
	switch {
	case err != nil:
		add(Check{Name: "ui", Status: CheckFail,
			Detail:  fmt.Sprintf("%s 不可达: %v", o.UIURL, err),
			Recover: "起 web 应用（cd web && npm ci && SUPERADE_API_BASE=" + o.BaseURL + " npm run dev），或 --ui-url 指向实际地址"})
	case status >= 500:
		add(Check{Name: "ui", Status: CheckFail, Detail: fmt.Sprintf("%s 返回 %d", o.UIURL, status)})
	default:
		add(Check{Name: "ui", Status: CheckPass, Detail: fmt.Sprintf("%s HTTP %d", o.UIURL, status)})
	}

	// --- WebView 可用性（不可用不算故障：降级路径本身是交付行为）
	wv := DetectWebview(d.Shell)
	if wv.Available {
		add(Check{Name: "webview", Status: CheckPass, Detail: "绑定 " + wv.Shell + " 可用"})
	} else {
		add(Check{Name: "webview", Status: CheckInfo, Detail: wv.Reason})
	}

	// --- 前端决策
	br := DetectBrowser(d.GOOS, d.Env, d.LookPath)
	dec, derr := DecideFrontend(o.Frontend, wv, br)
	if derr != nil {
		var ge *GuideError
		if errors.As(derr, &ge) {
			add(Check{Name: "frontend", Status: CheckFail, Detail: ge.Message, Recover: ge.Recover})
		} else {
			add(Check{Name: "frontend", Status: CheckFail, Detail: derr.Error()})
		}
	} else {
		rep.Frontend = dec.Kind
		detail := "auto → " + dec.Kind
		if dec.Notice != "" {
			detail += "（" + dec.Notice + "）"
		}
		add(Check{Name: "frontend", Status: CheckPass, Detail: detail})
	}

	return rep
}

// HTTPStatusProbe 默认 HTTP 探测：拿到状态码；传输层错误返回 err。
func HTTPStatusProbe(ctx context.Context, url string) (int, error) {
	hc := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
