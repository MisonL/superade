package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/superade/superade/internal/harness"
)

// MISON-15：`superade doctor` 三查——server 可达、凭据有效、runtime 在线，
// 输出结构化结论（每项 pass/fail/skipped + 细节），任一 fail 则非 0 退出。
// 判定依据全部走公开端点：/healthz、/api/v1/auth/me、/api/v1/runtimes。
// MISON-31 增补第四查：本机已安装 harness 枚举——列出 StandardRegistry 全部
// 适配器及探测结果（版本/能力/未装原因）。本机是 daemon 执行机时这项才致命，
// 纯连远程 server 的机器没装也属正常，因此一个都没探测到时给 info（列出但未安装）
// 而不计入 fail，不改变退出码。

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
	hCheck, harnesses := checkHarnesses()
	checks = append(checks, hCheck)

	allPass := true
	for _, c := range checks {
		// info 是纯枚举项（harness 未安装不计入就绪失败，见文件头注释）。
		if c.Status != statusPass && c.Status != statusInfo {
			allPass = false
		}
	}
	doc := map[string]any{"ok": allPass, "server": t.Server, "checks": checks, "harnesses": harnesses}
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
	// statusInfo 只呈现事实、不计入就绪失败（doctor 现有三查的 pass/fail/skipped 语义不变）。
	statusInfo = "info"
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

// harnessView 是 doctor 第四查的结构化枚举项（MISON-31）：
// StandardRegistry 全部一等公民适配器与各自的本机探测结果。
type harnessView struct {
	Name         string          `json:"name"`
	Installed    bool            `json:"installed"`
	Version      string          `json:"version,omitempty"`
	Capabilities map[string]bool `json:"capabilities,omitempty"`
	Error        string          `json:"error,omitempty"`
}

// checkHarnesses 枚举本机 harness：每个适配器跑 Detect()（LookPath + --version 探针，
// 适配器内部各带 10s 上限）。≥1 个可用为 pass；全不可用给 info 枚举——daemon 可以在
// 别的机器跑，纯连远程 server 的本机没装 CLI 不算故障，不计入退出码。
func checkHarnesses() (check, []harnessView) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reg := harness.StandardRegistry(envOr("SUPERADE_CLAUDE_BIN", ""), envOr("SUPERADE_QWEN_BIN", ""))
	views := make([]harnessView, 0, 2)
	var installed, missing []string
	for _, a := range reg.OrderedAdapters() {
		v := harnessView{Name: a.Name()}
		caps, err := a.Detect(ctx)
		if err != nil {
			v.Error = truncateLine(err.Error(), 160)
			views = append(views, v)
			missing = append(missing, a.Name())
			continue
		}
		v.Installed = true
		v.Version = harness.VersionOf(ctx, a)
		v.Capabilities = harness.CapsMap(caps)
		views = append(views, v)
		label := a.Name()
		if v.Version != "" {
			label += " v" + v.Version
		}
		installed = append(installed, label)
	}
	detail := "已安装: " + strings.Join(installed, ", ")
	if len(missing) > 0 {
		detail += " · 未安装: " + strings.Join(missing, ", ")
	}
	if len(installed) > 0 {
		return check{Name: "harness", Status: statusPass, Detail: detail}, views
	}
	return check{Name: "harness", Status: statusInfo,
		Detail:  "本机未探测到任何 harness CLI（daemon 连远程 server 不受影响；本机执行 run 需要至少一个）",
		Recover: "安装 claude 或 qwen 后用 superade daemon start；非常规路径用 SUPERADE_CLAUDE_BIN / SUPERADE_QWEN_BIN 指定",
	}, views
}

// truncateLine 压掉换行并限长（探测错误只取摘要，不进细节全文）。
func truncateLine(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) > max {
		s = s[:max]
	}
	return s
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
