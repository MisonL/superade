package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/httpx"
)

// MISON-15 CLI 契约测试（httptest，无需 PostgreSQL）：命令面、flag、
// 输出包络、错误码与退出码。真整站端到端见 e2e_pg_test.go。

// cliEnv 隔离 HOME 与全部相关环境变量，保证测试不受开发者 shell 影响。
func cliEnv(t *testing.T, serverURL, token, ws string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"SUPERADE_SERVER_URL", "SUPERADE_TOKEN", "SUPERADE_WORKSPACE_ID",
		"SUPERADE_AGENT_TOKEN", "SUPERADE_PASSWORD", "SUPERADE_DATABASE_URL"} {
		t.Setenv(k, "")
	}
	if serverURL != "" {
		t.Setenv("SUPERADE_SERVER_URL", serverURL)
	}
	if token != "" {
		t.Setenv("SUPERADE_TOKEN", token)
	}
	if ws != "" {
		t.Setenv("SUPERADE_WORKSPACE_ID", ws)
	}
}

func cliRun(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	so, se := &strWriter{}, &strWriter{}
	code = runCLI(context.Background(), args, so, se)
	return code, so.s, se.s
}

type strWriter struct{ s string }

func (w *strWriter) Write(p []byte) (int, error) { w.s += string(p); return len(p), nil }

// parseOK 断言 stdout 是合法 JSON 成功包络（jq 解析等价：encoding/json 全量校验）。
func parseOK(t *testing.T, stdout string) map[string]any {
	t.Helper()
	if !json.Valid([]byte(stdout)) {
		t.Fatalf("stdout 不是合法 JSON:\n%s", stdout)
	}
	var doc struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if !doc.OK || len(doc.Data) == 0 {
		t.Fatalf("expected ok envelope, got:\n%s", stdout)
	}
	var data map[string]any
	if err := json.Unmarshal(doc.Data, &data); err != nil {
		t.Fatalf("data not object: %v", err)
	}
	return data
}

// parseErr 断言 stdout 是失败包络。
func parseErr(t *testing.T, stdout string) (code, message, recoverHint string) {
	t.Helper()
	if !json.Valid([]byte(stdout)) {
		t.Fatalf("error output is not valid JSON:\n%s", stdout)
	}
	var doc struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Recover string `json:"recover"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || doc.Error == nil {
		t.Fatalf("expected error envelope, got:\n%s (err=%v)", stdout, err)
	}
	return doc.Error.Code, doc.Error.Message, doc.Error.Recover
}

// parseFlatOK 断言扁平成功 JSON（init/login 的历史契约：ok 在顶层）。
func parseFlatOK(t *testing.T, stdout string) map[string]any {
	t.Helper()
	if !json.Valid([]byte(stdout)) {
		t.Fatalf("stdout 不是合法 JSON:\n%s", stdout)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["ok"] != true {
		t.Fatalf("expected ok=true, got:\n%s", stdout)
	}
	return doc
}

// newStub 返回带 JSON 写回工具的 httptest server。
func newStub(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestLoginWritesCredsAndWorkspace(t *testing.T) {
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_PASSWORD", "p4ss-phrase-long-enough")
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"user":   map[string]string{"id": "u1", "email": "a@b.c", "name": "A"},
				"bundle": map[string]any{"access_token": "tok-1", "refresh_token": "rt-1", "expires_in": 900},
			})
		case "/api/v1/auth/me":
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "no", nil)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"user": map[string]string{"id": "u1"}, "workspace": "ws_9", "role": "owner",
			})
		default:
			http.NotFound(w, r)
		}
	})
	code, out, _ := cliRun(t, "login", "--server", srv.URL, "--email", "a@b.c")
	if code != 0 {
		t.Fatalf("login exit=%d out=%s", code, out)
	}
	// init/login 保持既有扁平成功输出（首启漏斗脚本依赖），不走 ok/data 包络。
	doc := parseFlatOK(t, out)
	if doc["mode"] != "login" || doc["workspace_id"] != "ws_9" {
		t.Fatalf("out = %v", doc)
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".superade", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c savedCreds
	if json.Unmarshal(raw, &c) != nil {
		t.Fatalf("creds not json: %s", raw)
	}
	if c.AccessToken != "tok-1" || c.WorkspaceID != "ws_9" || c.Server != srv.URL {
		t.Fatalf("creds = %+v", c)
	}
	fi, _ := os.Stat(filepath.Join(os.Getenv("HOME"), ".superade", "credentials.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("creds mode = %v, want 0600", fi.Mode())
	}
}

func TestInitSavesWorkspaceFromBootstrap(t *testing.T) {
	cliEnv(t, "", "", "")
	t.Setenv("SUPERADE_PASSWORD", "p4ss-phrase-long-enough")
	var gotBody map[string]any
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{
			"user":      map[string]string{"id": "u1", "email": "a@b.c"},
			"bundle":    map[string]any{"access_token": "tok-i", "refresh_token": "rt-i", "expires_in": 900},
			"workspace": map[string]any{"workspace_id": "ws_5", "role": "owner"},
		})
	})
	code, out, _ := cliRun(t, "init", "--server", srv.URL, "--email", "a@b.c",
		"--name", "Owner", "--workspace", "slu", "--workspace-name", "空间")
	if code != 0 {
		t.Fatalf("init exit=%d out=%s", code, out)
	}
	if gotBody["workspace_slug"] != "slu" || gotBody["workspace_name"] != "空间" {
		t.Fatalf("bootstrap body = %v", gotBody)
	}
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".superade", "credentials.json"))
	var c savedCreds
	_ = json.Unmarshal(raw, &c)
	if c.WorkspaceID != "ws_5" {
		t.Fatalf("creds workspace = %+v", c)
	}
}

func TestIssueCreateDescriptionFileAndHeaders(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/issues" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tk" {
			t.Errorf("auth header = %q", got)
		}
		if got := r.Header.Get("X-Workspace-ID"); got != "ws1" {
			t.Errorf("workspace header = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if m["title"] != "报表导出" {
			t.Errorf("title = %v", m["title"])
		}
		if m["description"] != "第一行\n第二行" {
			t.Errorf("description = %q", m["description"])
		}
		if m["ci_mode"] != "none" {
			t.Errorf("ci_mode = %v", m["ci_mode"])
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": "iss_1", "number": 1, "status": "todo"})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	desc := filepath.Join(t.TempDir(), "desc.txt")
	if err := os.WriteFile(desc, []byte("第一行\n第二行\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cliRun(t, "issue", "create", "--title", "报表导出",
		"--description-file", desc, "--ci-mode", "none")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	if data["id"] != "iss_1" {
		t.Fatalf("data = %v", data)
	}
}

func TestIssueCreateMissingTitle(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "", "")
	code, out, _ := cliRun(t, "issue", "create", "--description", "x")
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "--title") {
		t.Fatalf("error = %s %s", ec, em)
	}
}

func TestIssueListPassesQuery(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("project_id") != "P1" || q.Get("limit") != "5" || q.Get("status") != "todo" {
			t.Errorf("query = %v", q)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
			map[string]any{"id": "iss_1", "status": "todo", "title": "a"},
		}})
	})
	cliEnv(t, srv.URL, "tk", "")
	code, out, _ := cliRun(t, "issue", "list", "--project", "P1", "--status", "todo", "--limit", "5")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	items, _ := data["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", data["items"])
	}
}

func TestUnknownFlagAndCommandAreUsageErrors(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "tk", "")
	code, out, _ := cliRun(t, "issue", "list", "--nope")
	if code != exitUsage {
		t.Fatalf("bad flag exit = %d", code)
	}
	if ec, _, _ := parseErr(t, out); ec != "invalid_args" {
		t.Fatalf("bad flag code = %s", ec)
	}
	code, out, _ = cliRun(t, "issue", "bogus")
	if code != exitUsage {
		t.Fatalf("bad subcommand exit = %d", code)
	}
	if ec, _, _ := parseErr(t, out); ec != "invalid_args" {
		t.Fatalf("bad subcommand code = %s", ec)
	}
	code, _, _ = cliRun(t, "nonsense")
	if code != exitUsage {
		t.Fatalf("unknown command exit = %d", code)
	}
}

func TestForbiddenPassthrough(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runs/run_1/review" && r.Method == http.MethodPost {
			httpx.WriteError(w, http.StatusForbidden, "forbidden", "只有 user 可以批准或打回评审", nil)
			return
		}
		http.NotFound(w, r)
	})
	cliEnv(t, srv.URL, "agent-tok", "ws1")
	code, out, _ := cliRun(t, "review", "approve", "run_1")
	if code != exitFailure {
		t.Fatalf("exit = %d, want 1", code)
	}
	ec, _, recoverHint := parseErr(t, out)
	if ec != "forbidden" {
		t.Fatalf("code = %s, want forbidden（服务端 user-only 约束必须如实透出）", ec)
	}
	if recoverHint == "" {
		t.Fatal("recover hint missing")
	}
}

func TestReviewRejectRequiresReasonAndPassesBody(t *testing.T) {
	var lastBody map[string]any
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &lastBody)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": "run_1", "state": "queued", "attempt": 2})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "review", "reject", "run_1")
	if code != exitUsage {
		t.Fatalf("reject without reason exit = %d, want 2", code)
	}
	if ec, em, _ := parseErr(t, out); ec != "invalid_args" || !strings.Contains(em, "--reason") {
		t.Fatalf("error = %s %s", ec, em)
	}
	code, out, _ = cliRun(t, "review", "reject", "run_1", "--reason", "缺回归测试")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	if lastBody["decision"] != "reject" || lastBody["reason"] != "缺回归测试" {
		t.Fatalf("body = %v", lastBody)
	}
	data := parseOK(t, out)
	if data["state"] != "queued" || data["attempt"].(float64) != 2 {
		t.Fatalf("data = %v", data)
	}
}

func TestServerUnreachableAndMissingCreds(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:1", "tk", "")
	code, out, _ := cliRun(t, "issue", "list")
	if code != exitFailure {
		t.Fatalf("exit = %d", code)
	}
	if ec, _, _ := parseErr(t, out); ec != "server_unreachable" {
		t.Fatalf("code = %s", ec)
	}
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	cliEnv(t, srv.URL, "", "") // 无 token、无登录态
	code, out, _ = cliRun(t, "run", "list")
	if code != exitFailure {
		t.Fatalf("exit = %d", code)
	}
	if ec, _, recoverHint := parseErr(t, out); ec != "missing_credentials" || !strings.Contains(recoverHint, "login") {
		t.Fatalf("code/recover = %s / %s", ec, recoverHint)
	}
}

func TestCorruptCredentialsFail(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "", "")
	p := filepath.Join(os.Getenv("HOME"), ".superade")
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "credentials.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cliRun(t, "issue", "list")
	if code != exitFailure {
		t.Fatalf("exit = %d", code)
	}
	if ec, _, _ := parseErr(t, out); ec != "credentials_corrupt" {
		t.Fatalf("code = %s（坏凭据必须报出来，不能当未登录静默回退）", ec)
	}
}

func TestRunLogPassthrough(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runs/run_7/transcript" {
			http.NotFound(w, r)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
			map[string]any{"seq": 1, "kind": "tool_output", "payload": map[string]any{"text": "go test"}},
		}})
	})
	cliEnv(t, srv.URL, "tk", "")
	code, out, _ := cliRun(t, "run", "log", "run_7")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	items := data["items"].([]any)
	if items[0].(map[string]any)["kind"] != "tool_output" {
		t.Fatalf("items = %v", items)
	}
}

func TestReviewListFiltersReviewState(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("active") != "true" {
			t.Errorf("review list must query active runs, query=%v", r.URL.Query())
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
			map[string]any{"id": "run_1", "state": "queued"},
			map[string]any{"id": "run_2", "state": "review"},
			map[string]any{"id": "run_3", "state": "review"},
		}})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "review", "list")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	items := data["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("review items = %v", items)
	}
	if data["scanned_active"].(float64) != 3 {
		t.Fatalf("scanned_active = %v", data["scanned_active"])
	}
}

func TestDoctorAllPass(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, "ok")
		case "/api/v1/auth/me":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"user": map[string]string{"id": "u1", "email": "e@x.cn"}, "workspace": "ws1", "role": "owner",
			})
		case "/api/v1/runtimes":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
				map[string]any{"id": "rt1", "name": "mison-mac", "status": "online"},
			}})
		default:
			http.NotFound(w, r)
		}
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "doctor")
	if code != 0 {
		t.Fatalf("doctor exit=%d out=%s", code, out)
	}
	var doc struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
		Harnesses []struct {
			Name      string `json:"name"`
			Installed bool   `json:"installed"`
		} `json:"harnesses"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.OK || len(doc.Checks) != 4 {
		t.Fatalf("doc = %s", out)
	}
	want := []string{"server", "credentials", "runtime", "harness"}
	for i, c := range doc.Checks {
		if c.Name != want[i] {
			t.Fatalf("check[%d] = %+v", i, c)
		}
		// harness 第四查是枚举项：本机装了 CLI 为 pass，没装为 info（不计入就绪失败）。
		if i == 3 {
			if c.Status != "pass" && c.Status != "info" {
				t.Fatalf("harness check = %+v", c)
			}
			continue
		}
		if c.Status != "pass" {
			t.Fatalf("check[%d] = %+v", i, c)
		}
	}
	// 枚举恒列全部一等公民 harness（MISON-31），与安装态无关。
	if len(doc.Harnesses) != 2 || doc.Harnesses[0].Name != "claude-code" || doc.Harnesses[1].Name != "qwen-code" {
		t.Fatalf("harnesses = %+v", doc.Harnesses)
	}
}

// MISON-31：doctor 第四查枚举本机 harness 探测结果——两个一等公民适配器
// （claude-code / qwen-code）都列，注入假 CLI 时 installed/version/capabilities 齐全；
// 无头 harness 的 steer_in_flight 必须为 false（能力协商降级口径与简报一致）。
func TestDoctorHarnessEnumeration(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, "ok")
		case "/api/v1/auth/me":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"user": map[string]string{"id": "u1", "email": "e@x.cn"}, "workspace": "ws1", "role": "owner",
			})
		case "/api/v1/runtimes":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
				map[string]any{"id": "rt1", "name": "mison-mac", "status": "online"},
			}})
		default:
			http.NotFound(w, r)
		}
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	fake := filepath.Join(t.TempDir(), "fake-cli")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo 9.9.9-fake; exit 0 ;;\nesac\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUPERADE_CLAUDE_BIN", fake)
	t.Setenv("SUPERADE_QWEN_BIN", fake)
	code, out, _ := cliRun(t, "doctor")
	if code != 0 {
		t.Fatalf("doctor exit=%d out=%s", code, out)
	}
	var doc struct {
		OK        bool `json:"ok"`
		Harnesses []struct {
			Name         string          `json:"name"`
			Installed    bool            `json:"installed"`
			Version      string          `json:"version"`
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"harnesses"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.OK || len(doc.Harnesses) != 2 {
		t.Fatalf("doc = %s", out)
	}
	for _, h := range doc.Harnesses {
		if !h.Installed || h.Version != "9.9.9-fake" {
			t.Fatalf("假 CLI 应被探测为已安装: %+v", h)
		}
		if !h.Capabilities["resume"] || !h.Capabilities["usage_schema"] {
			t.Fatalf("能力枚举缺失: %+v", h)
		}
		if h.Capabilities["steer_in_flight"] {
			t.Fatalf("无头 harness 不得声明 steer_in_flight: %+v", h)
		}
	}
	// text 模式同样列出（人读口径）。
	code, out, _ = cliRun(t, "doctor", "--output", "text")
	if code != 0 || !strings.Contains(out, "harness: pass") || !strings.Contains(out, "qwen-code v9.9.9-fake") {
		t.Fatalf("text doctor = (%d) %s", code, out)
	}
}

func TestDoctorCredentialsFailSkipsRuntime(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, "ok")
		case "/api/v1/auth/me":
			httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "invalid credentials", nil)
		default:
			httpx.WriteError(w, http.StatusForbidden, "forbidden", "no", nil)
		}
	})
	cliEnv(t, srv.URL, "expired-token", "")
	code, out, _ := cliRun(t, "doctor")
	if code != exitFailure {
		t.Fatalf("doctor exit = %d, want 1", code)
	}
	if !strings.Contains(out, "\"name\": \"credentials\"") || !strings.Contains(out, statusFail) {
		t.Fatalf("out = %s", out)
	}
	if !strings.Contains(out, statusSkipped) {
		t.Fatalf("runtime check must be skipped when credentials fail: %s", out)
	}
}

func TestDaemonStartMissingToken(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "", "")
	code, out, _ := cliRun(t, "daemon", "start")
	if code != exitFailure {
		t.Fatalf("exit = %d", code)
	}
	ec, _, recoverHint := parseErr(t, out)
	if ec != "missing_agent_token" || !strings.Contains(recoverHint, "SUPERADE_AGENT_TOKEN") {
		t.Fatalf("code/recover = %s / %s", ec, recoverHint)
	}
	if strings.Contains(recoverHint, "daemon start --token") {
		t.Fatal("recover hint must not suggest putting the token on argv")
	}
}

func TestDaemonStartCleanCancel(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:1", "", "")
	t.Setenv("SUPERADE_AGENT_TOKEN", "agent-tok")
	so, se := &strWriter{}, &strWriter{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	code := runDaemonStart(ctx, nil, so, se)
	if code != exitOK {
		t.Fatalf("exit = %d stderr = %s", code, se.s)
	}
	// 起止各一条机器可读事件（两行 JSON 文档）。
	dec := json.NewDecoder(strings.NewReader(so.s))
	var events []string
	for dec.More() {
		var ev map[string]any
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("event not json: %v (%s)", err, so.s)
		}
		events = append(events, ev["event"].(string))
	}
	if len(events) != 2 || events[0] != "daemon_started" || events[1] != "daemon_stopped" {
		t.Fatalf("events = %v, out = %s", events, so.s)
	}
}

func TestDaemonWSURLConversion(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://127.0.0.1:8080", "ws://127.0.0.1:8080/api/v1/daemon/ws"},
		{"https://ade.example.cn/", "wss://ade.example.cn/api/v1/daemon/ws"},
		{"ws://host:9/api/v1/daemon/ws", "ws://host:9/api/v1/daemon/ws"},
	} {
		got, e := daemonWSURL(tc.in)
		if e != nil || got != tc.want {
			t.Fatalf("daemonWSURL(%s) = %s, %v; want %s", tc.in, got, e, tc.want)
		}
	}
	if _, e := daemonWSURL("ftp://x"); e == nil || e.Code != "invalid_args" {
		t.Fatalf("bad scheme must be usage error, got %+v", e)
	}
}

func TestTextOutputMode(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{
			map[string]any{"id": "iss_1", "status": "todo", "title": "甲"},
		}})
	})
	cliEnv(t, srv.URL, "tk", "")
	code, out, _ := cliRun(t, "issue", "list", "--output", "text")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	if !strings.Contains(out, "iss_1") || !strings.Contains(out, "甲") {
		t.Fatalf("text render = %q", out)
	}
	// 非法 output 值是参数错误
	code, _, _ = cliRun(t, "issue", "list", "--output", "yaml")
	if code != exitUsage {
		t.Fatalf("bad output exit = %d", code)
	}
}

func TestPositionalBeforeFlags(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/issues/iss_9" {
			http.NotFound(w, r)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": "iss_9", "title": "位置参数"})
	})
	cliEnv(t, srv.URL, "tk", "")
	code, out, _ := cliRun(t, "issue", "show", "iss_9", "--output", "json")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	if parseOK(t, out)["id"] != "iss_9" {
		t.Fatalf("data = %s", out)
	}
}
