package main

import (
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"sort"
	"time"
)

// MISON-15：`superade doctor` 三查——server 可达、凭据有效、runtime 在线，
// 输出结构化结论（每项 pass/fail/skipped + 细节），任一 fail 则非 0 退出。
// 判定依据全部走公开端点：/healthz、/api/v1/auth/me、/api/v1/runtimes。

func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "server base URL（默认 env SUPERADE_SERVER_URL 或登录态）")
	workspace := fs.String("workspace", "", "workspace id（默认 env SUPERADE_WORKSPACE_ID 或登录态）")
	output := fs.String("output", "", "输出格式 json|text（默认 json）")
	pos, err := parseSet(fs, args)
	if err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs("doctor: "+err.Error()))
	}
	if len(pos) > 0 {
		return reportError(stdout, stderr, "json", invalidArgs("doctor: 不接受位置参数"))
	}
	t, terr := resolveTarget(*server, *workspace, *output)
	if terr != nil {
		return reportError(stdout, stderr, "json", terr)
	}
	checks := []check{}
	checks = append(checks, checkServerReachable(t))
	credCheck := checkCredentials(t)
	checks = append(checks, credCheck)
	checks = append(checks, checkRuntimeOnline(t, credCheck.Status == statusPass))

	allPass := true
	for _, c := range checks {
		if c.Status != statusPass {
			allPass = false
		}
	}
	doc := map[string]any{"ok": allPass, "server": t.Server, "checks": checks}
	if t.Output == "text" {
		for _, c := range checks {
			line := c.Name + ": " + c.Status
			if c.Detail != "" {
				line += " — " + c.Detail
			}
			if c.Recover != "" {
				line += "（recover: " + c.Recover + "）"
			}
			_, _ = io.WriteString(stdout, line+"\n")
		}
	} else {
		if e := writeJSON(stdout, doc); e != nil {
			return reportError(stdout, stderr, t.Output, e)
		}
	}
	if !allPass {
		return exitFailure
	}
	return exitOK
}

const (
	statusPass    = "pass"
	statusFail    = "fail"
	statusSkipped = "skipped"
)

type check struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
	Recover string `json:"recover,omitempty"`
}

// checkServerReachable 只要拿到任意 HTTP 响应就算可达（含 4xx/5xx——说明
// 端口后面有服务在应答）；连接层错误才算不可达。
func checkServerReachable(t target) check {
	hc := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	resp, err := hc.Get(t.Server + "/healthz")
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return check{Name: "server", Status: statusFail,
			Detail:  unwrapURLSError(err).Error(),
			Recover: "确认 server 进程在跑、SUPERADE_SERVER_URL 指向正确地址"}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	status := statusPass
	detail := http.StatusText(resp.StatusCode)
	if resp.StatusCode >= 500 {
		status = statusFail
		detail = http.StatusText(resp.StatusCode) + ": " + string(body)
	}
	return check{Name: "server", Status: status,
		Detail: detail + " (" + itoa64(latency) + "ms)"}
}

// checkCredentials 凭据有效性：GET /auth/me。未配置 token 单独给
// missing_credentials，避免把"没登录"报成"凭据无效"。
func checkCredentials(t target) check {
	if t.Token == "" {
		return check{Name: "credentials", Status: statusFail,
			Detail:  "未登录且未设置 SUPERADE_TOKEN",
			Recover: "superade login --server " + t.Server + " --email <email>"}
	}
	a := newAPI(t, io.Discard, io.Discard)
	data, e := a.call("GET", "/auth/me", nil, nil)
	if e != nil {
		return check{Name: "credentials", Status: statusFail,
			Detail: e.Code + ": " + e.Message, Recover: e.Recover}
	}
	var me struct {
		User struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"user"`
		Workspace string `json:"workspace"`
		Role      string `json:"role"`
	}
	if err := json.Unmarshal(data, &me); err != nil {
		return check{Name: "credentials", Status: statusFail,
			Detail: "auth/me 响应无法解析: " + err.Error(), Recover: recoverFor("bad_response")}
	}
	detail := "user=" + firstNonEmpty(me.User.Email, me.User.ID)
	if me.Workspace != "" {
		detail += " workspace=" + me.Workspace
	}
	if me.Role != "" {
		detail += " role=" + me.Role
	}
	return check{Name: "credentials", Status: statusPass, Detail: detail}
}

// checkRuntimeOnline runtime 在线：/api/v1/runtimes 里 status=online 计数。
// 凭据不可用时无从查起，标 skipped（也是未就绪，整体 ok=false）。
func checkRuntimeOnline(t target, credOK bool) check {
	if !credOK {
		return check{Name: "runtime", Status: statusSkipped,
			Detail:  "凭据检查未通过，跳过",
			Recover: "先修 credentials 检查，再复跑 superade doctor"}
	}
	a := newAPI(t, io.Discard, io.Discard)
	data, e := a.call("GET", "/runtimes", nil, nil)
	if e != nil {
		return check{Name: "runtime", Status: statusFail,
			Detail: e.Code + ": " + e.Message, Recover: e.Recover}
	}
	var doc struct {
		Items []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return check{Name: "runtime", Status: statusFail,
			Detail: "runtimes 响应无法解析: " + err.Error(), Recover: recoverFor("bad_response")}
	}
	var online, offline []string
	for _, r := range doc.Items {
		label := firstNonEmpty(r.Name, r.ID)
		if r.Status == "online" {
			online = append(online, label)
		} else {
			offline = append(offline, label)
		}
	}
	if len(online) > 0 {
		sort.Strings(online)
		return check{Name: "runtime", Status: statusPass,
			Detail: itoa64(int64(len(online))) + " online: " + joinComma(online)}
	}
	if len(doc.Items) == 0 {
		return check{Name: "runtime", Status: statusFail,
			Detail:  "该空间还没有注册过 runtime",
			Recover: "在要执行 run 的机器上 superade daemon start（agent token 走 SUPERADE_AGENT_TOKEN）"}
	}
	sort.Strings(offline)
	return check{Name: "runtime", Status: statusFail,
		Detail:  "0 online / " + itoa64(int64(len(offline))) + " offline: " + joinComma(offline),
		Recover: "启动或恢复 daemon 进程：superade daemon start；断线后 runtime 状态由心跳刷新"}
}

func joinComma(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [24]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
