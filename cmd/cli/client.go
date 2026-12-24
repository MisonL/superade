package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// MISON-15：CLI 与 server 的通信层与输出契约（SPEC-P1-03 §0/§10）。
//
// 机器可读约定（agent-first）：
//   - 成功（--output json，默认）：stdout 输出 {"ok":true,"data":<server data>}；
//   - 失败：stdout 输出 {"error":{"code":...,"message":...,"recover":...}}，退出码非 0；
//   - 退出码：0 成功；1 运行时/凭据/API 失败；2 用法与参数错误。
//   - token 只从登录态文件或 SUPERADE_TOKEN 环境变量读取，绝不作为命令行参数
//     （shell 历史会明文留痕；AGENTS §7）。
//   - 只走公开 REST（/api/v1），鉴权/角色约束由服务端强制，CLI 如实透出 403 等错误码。

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// maxFileBytes 与 server httpx.MaxBody 对齐：超过就拒，不截断（截断等于静默吞错）。
const maxFileBytes = 1 << 20

// cliError 是 CLI 侧唯一错误形态；Recover 给可执行的恢复指引（SPEC-P1-03 §10
// "失败输出结构化阶段与原因码 + 恢复指引"）。
type cliError struct {
	Code    string
	Message string
	Recover string
	Exit    int
}

func (e *cliError) Error() string {
	if e.Recover != "" {
		return e.Code + ": " + e.Message + " (recover: " + e.Recover + ")"
	}
	return e.Code + ": " + e.Message
}

func newCliError(code, msg, recoverHint string, exit int) *cliError {
	return &cliError{Code: code, Message: msg, Recover: recoverHint, Exit: exit}
}

func invalidArgs(msg string) *cliError {
	return newCliError("invalid_args", msg, "查看 superade --help 与对应子命令 --help", exitUsage)
}

// ------------------------------------------------------------ 目标解析

// target 是一次调用的目标：server 基址、Bearer token、workspace 与输出格式。
type target struct {
	Server    string
	Token     string
	Workspace string
	Output    string
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolveTarget 按 显式 flag > 环境变量 > 登录态文件 > 内置默认 的优先级定目标。
// 登录态文件损坏要报错而不是当作未登录：静默回退会让人带着坏文件反复撞墙。
func resolveTarget(serverFlag, workspaceFlag, outputFlag string) (target, *cliError) {
	creds, hasCreds, credErr := loadCreds()
	if credErr != nil {
		return target{}, credErr
	}
	t := target{
		Server: firstNonEmpty(serverFlag, os.Getenv("SUPERADE_SERVER_URL"),
			credsField(creds, hasCreds, func(c savedCreds) string { return c.Server }),
			"http://127.0.0.1:8080"),
		Token: firstNonEmpty(os.Getenv("SUPERADE_TOKEN"), creds.AccessToken),
		Workspace: firstNonEmpty(workspaceFlag, os.Getenv("SUPERADE_WORKSPACE_ID"),
			credsField(creds, hasCreds, func(c savedCreds) string { return c.WorkspaceID })),
		Output: firstNonEmpty(outputFlag, "json"),
	}
	base, err := url.Parse(t.Server)
	// ws/wss 一并放行：daemon start 沿用 cmd/daemon 的 SUPERADE_SERVER_URL
	// （历史上就是 WS 地址），REST 命令拿到 ws 会在请求层如实报错。
	if err != nil || !isHTTPorWS(base.Scheme) || base.Host == "" {
		return target{}, invalidArgs("server 地址非法: " + t.Server)
	}
	if t.Output != "json" && t.Output != "text" {
		return target{}, invalidArgs("--output 只能是 json|text")
	}
	return t, nil
}

func isHTTPorWS(scheme string) bool {
	return scheme == "http" || scheme == "https" || scheme == "ws" || scheme == "wss"
}

func credsField(c savedCreds, ok bool, f func(savedCreds) string) string {
	if !ok {
		return ""
	}
	return f(c)
}

// loadCreds 读 ~/.superade/credentials.json；文件不存在返回 (zero,false,nil)。
func loadCreds() (savedCreds, bool, *cliError) {
	p := credsPath()
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return savedCreds{}, false, nil
	}
	if err != nil {
		return savedCreds{}, false, newCliError("credentials_unreadable",
			fmt.Sprintf("读取凭据文件失败: %v", err),
			"检查 "+p+" 权限，或重新 superade login", exitFailure)
	}
	var c savedCreds
	if err := json.Unmarshal(raw, &c); err != nil || c.AccessToken == "" {
		return savedCreds{}, false, newCliError("credentials_corrupt",
			"凭据文件不是合法 JSON 或缺 access_token",
			"重新 superade login --server <url> --email <email>", exitFailure)
	}
	return c, true, nil
}

// ------------------------------------------------------------------ API 客户端

type api struct {
	tgt  target
	hc   *http.Client
	out  io.Writer
	errw io.Writer
}

func newAPI(t target, out, errw io.Writer) *api {
	return &api{tgt: t, hc: &http.Client{Timeout: 15 * time.Second}, out: out, errw: errw}
}

type apiEnvelope struct {
	Error *struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
	Data json.RawMessage `json:"data"`
}

// call 调 /api/v1 端点并返回 data 原文（json.RawMessage，透传不重新编码，
// 避免视图字段在 CLI 里再维护一份会与 server 漂移）。
func (a *api) call(method, path string, q url.Values, body any) (json.RawMessage, *cliError) {
	if a.tgt.Token == "" {
		return nil, newCliError("missing_credentials", "未登录且未设置 SUPERADE_TOKEN",
			"superade login --server <url> --email <email>（口令走 SUPERADE_PASSWORD），或导出 SUPERADE_TOKEN", exitFailure)
	}
	u := strings.TrimRight(a.tgt.Server, "/") + "/api/v1" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, &cliError{Code: "invalid_args", Message: "请求体序列化失败: " + err.Error(), Exit: exitUsage}
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, u, rdr)
	if err != nil {
		return nil, invalidArgs(err.Error())
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+a.tgt.Token)
	if a.tgt.Workspace != "" {
		req.Header.Set("X-Workspace-ID", a.tgt.Workspace)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, newCliError("server_unreachable",
			fmt.Sprintf("%s %s 请求失败: %v", method, u, unwrapURLSError(err)),
			"确认 server 进程与 "+a.tgt.Server+" 可达；superade doctor 做三查", exitFailure)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes))
	if err != nil {
		return nil, newCliError("bad_response", "读取响应失败: "+err.Error(), "检查代理/网关是否截断响应", exitFailure)
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		code := "server_error"
		if resp.StatusCode >= 400 {
			code = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		return nil, newCliError(code,
			fmt.Sprintf("%s %s 返回了非 JSON 响应（HTTP %d）", method, path, resp.StatusCode),
			"确认 SUPERADE_SERVER_URL 指向 SuperADE server（/api/v1 JSON 契约）", exitFailure)
	}
	if resp.StatusCode < 400 {
		if len(env.Data) == 0 {
			return json.RawMessage("{}"), nil
		}
		return env.Data, nil
	}
	if env.Error != nil && env.Error.Code != "" {
		return nil, newCliError(env.Error.Code, env.Error.Message, recoverFor(env.Error.Code), exitFailure)
	}
	// 4xx/5xx 但无标准错误包络：按 HTTP 状态给稳定 code，不吞成成功。
	fallback := fmt.Sprintf("http_%d", resp.StatusCode)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		fallback = "unauthenticated"
	case resp.StatusCode == http.StatusForbidden:
		fallback = "forbidden"
	case resp.StatusCode == http.StatusNotFound:
		fallback = "not_found"
	case resp.StatusCode == http.StatusConflict:
		fallback = "conflict"
	}
	return nil, newCliError(fallback,
		fmt.Sprintf("%s %s 失败（HTTP %d）", method, path, resp.StatusCode),
		recoverFor(fallback), exitFailure)
}

func unwrapURLSError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// recoverFor 给常见服务端错误码附恢复指引；未知 code 原样透出、指引兜底到 doctor。
func recoverFor(code string) string {
	switch code {
	case "unauthenticated":
		return "登录态过期或无效：superade login 重新登录，或更新 SUPERADE_TOKEN"
	case "forbidden":
		return "服务端拒绝：review/merge 等仅 user 身份可执行（agent token 会被拒）；确认身份与空间成员关系"
	case "not_found":
		return "核对资源 id：superade issue list / superade run list"
	case "workspace_required":
		return "多空间账号需指明 --workspace 或 SUPERADE_WORKSPACE_ID"
	case "rate_limited":
		return "稍后重试（认证端点有限流）"
	case "reason_required":
		return "打回必须带原因：superade review reject <run-id> --reason \"...\"（多行用 --reason-file）"
	case "not_in_review", "illegal_transition", "conflict", "fenced", "head_sha_mismatch":
		return "状态已变化：先 superade run show <run-id> 看当前状态与 allowed_next_states"
	case "internal_error", "server_error":
		return "服务端内部错误：查 server 日志（request_id 可与响应 details 关联）"
	default:
		return "superade doctor 检查连通与凭据；仍失败带 code 报障"
	}
}

// ------------------------------------------------------------- 输出与执行壳

// writeOK 按 --output 渲染成功结果；data 为服务端原文。
func (a *api) writeOK(data json.RawMessage) *cliError {
	if a.tgt.Output == "text" {
		writeText(a.out, data)
		return nil
	}
	return writeJSON(a.out, map[string]any{"ok": true, "data": data})
}

func writeJSON(w io.Writer, v any) *cliError {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return newCliError("write_failed", "写出 JSON 失败: "+err.Error(), "", exitFailure)
	}
	return nil
}

// writeText 尽力人性化：对象按 key 排序逐行，列表打印常见列。
func writeText(w io.Writer, data json.RawMessage) {
	var items struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(data, &items); err == nil && items.Items != nil {
		for _, m := range items.Items {
			fmt.Fprint(w, textRow(m))
			fmt.Fprintln(w)
		}
		return
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		_, _ = w.Write(data)
		return
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s: %s\n", k, textValue(obj[k]))
	}
}

func textRow(m map[string]any) string {
	var b strings.Builder
	for _, k := range []string{"id", "state", "status", "title", "decision", "kind", "seq"} {
		if v, ok := m[k]; ok {
			fmt.Fprintf(&b, "%v\t", textValue(v))
		}
	}
	if b.Len() == 0 {
		return textValue(m)
	}
	return strings.TrimRight(b.String(), "\t")
}

func textValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return x
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(raw)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// reportError 输出失败：json 模式走 stdout 错误包络（agent 只看一个通道），
// text 模式走 stderr 人读行。返回进程退出码。
func reportError(out, errw io.Writer, output string, e *cliError) int {
	if e.Exit == 0 {
		e.Exit = exitFailure
	}
	if output == "text" {
		fmt.Fprintf(errw, "error: %s: %s\n", e.Code, e.Message)
		if e.Recover != "" {
			fmt.Fprintf(errw, "recover: %s\n", e.Recover)
		}
		return e.Exit
	}
	env := map[string]any{"error": map[string]string{
		"code": e.Code, "message": e.Message, "recover": e.Recover,
	}}
	_ = writeJSON(out, env)
	return e.Exit
}

// command 是子命令两段式：先在 flagset 上注册自己的 flag（setup 阶段），
// 返回的执行函数在「公共 flag + 自有 flag + 位置参数」全部解析完成后调用。
// 两段式是必需的：flag 包按注册表解析，先解析会认不出尚未注册的私有 flag。
type command func(fs *flag.FlagSet) func(a *api, pos []string) *cliError

// runCommand 统一「注册 flag → 解析 → 定目标 → 执行」骨架；
// 任何 *cliError 渲染后转成退出码。
func runCommand(name string, args []string, stdout, stderr io.Writer, setup command) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "server base URL（默认 env SUPERADE_SERVER_URL 或登录态）")
	workspace := fs.String("workspace", "", "workspace id（默认 env SUPERADE_WORKSPACE_ID 或登录态）")
	output := fs.String("output", "", "输出格式 json|text（默认 json）")
	execute := setup(fs)
	pos, err := parseSet(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs(name+": "+err.Error()))
	}
	t, terr := resolveTarget(*server, *workspace, *output)
	if terr != nil {
		return reportError(stdout, stderr, "json", terr)
	}
	a := newAPI(t, stdout, stderr)
	if e := execute(a, pos); e != nil {
		return reportError(stdout, stderr, t.Output, e)
	}
	return exitOK
}

// parseSet 支持位置参数在 flag 前（`issue show <id> --output text`）：
// 先摘掉开头的非 flag 词，再把余下交给 flag 包，末尾残留并入位置参数。
func parseSet(fs *flag.FlagSet, args []string) ([]string, error) {
	lead, rest := []string{}, args
	for i, a := range args {
		if strings.HasPrefix(a, "-") {
			lead, rest = args[:i], args[i:]
			break
		}
	}
	if err := fs.Parse(rest); err != nil {
		return nil, err
	}
	return append(lead, fs.Args()...), nil
}

// readFileArg 读多行文件参数（--description-file 风格）：不存在/超限/空内容
// 都是用户可见错误，不静默截断。
func readFileArg(path, flagName string) (string, *cliError) {
	f, err := os.Open(path)
	if err != nil {
		return "", invalidArgs(fmt.Sprintf("%s: 无法读取文件: %v", flagName, err))
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return "", invalidArgs(fmt.Sprintf("%s: 读取失败: %v", flagName, err))
	}
	if len(raw) > maxFileBytes {
		return "", invalidArgs(fmt.Sprintf("%s: 文件超过 1 MiB 上限", flagName))
	}
	return string(bytes.TrimRight(raw, "\n")), nil
}
