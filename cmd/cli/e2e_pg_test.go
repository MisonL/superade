package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/migrations"
)

// MISON-15 真整站端到端（CI postgres:17；本地未设 SUPERADE_TEST_DATABASE_URL 跳过）：
// 走真实 handler/service/状态机，CLI 命令面完成 issue create → run 可见 →
// review reject 带原因 → 再队列；同时钉住 user-only 约束的服务端强制与 CLI 如实透出。

func newRealServer(t *testing.T) (*httptest.Server, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; PostgreSQL e2e skipped (CI runs it on postgres:17)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("clie2e_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		c2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		_, _ = admin.Exec(c2, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		admin.Close(c2)
	})

	iss, err := identity.NewTokenIssuer([]byte(strings.Repeat("J", 32)))
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	chain := &audit.Appender{Key: []byte(strings.Repeat("C", 32))}
	idsvc, err := identity.NewService(identity.Deps{Pool: pool, Issuer: iss, Envelope: env, Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	gate := authz.RBAC{}
	ov, err := service.NewOverride(pool, gate, chain)
	if err != nil {
		t.Fatal(err)
	}
	hub := handler.NewDaemonHub(nil)
	domainSvc, err := service.New(pool, chain, service.Options{Steer: hub})
	if err != nil {
		t.Fatal(err)
	}
	hub.SetService(domainSvc)
	h, err := handler.New(handler.Deps{
		Identity: idsvc, Issuer: iss, Gate: gate, Override: ov, Domain: domainSvc, Hub: hub,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, pool
}

// apiCall 直连真实端点（模拟 daemon/评论触发等非 CLI 命令面动作）。
func apiCall(t *testing.T, method, url, token, ws string, body any) (int, map[string]any, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Error json.RawMessage `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope from %s %s: %q", method, url, raw)
	}
	parsed := func(rm json.RawMessage) map[string]any {
		if len(rm) == 0 {
			return nil
		}
		var m map[string]any
		if json.Unmarshal(rm, &m) != nil {
			return map[string]any{"raw": string(rm)}
		}
		return m
	}
	return resp.StatusCode, parsed(env.Data), parsed(env.Error)
}

func mustAPI(t *testing.T, method, url, token, ws string, body any) map[string]any {
	t.Helper()
	st, data, eerr := apiCall(t, method, url, token, ws, body)
	if st >= 400 {
		t.Fatalf("%s %s = %d, err=%v", method, url, st, eerr)
	}
	return data
}

func TestCLIIssueRunReviewEndToEnd(t *testing.T) {
	srv, pool := newRealServer(t)
	ctx := context.Background()

	cliEnv(t, srv.URL, "", "")
	email := fmt.Sprintf("owner-%d@local.test", time.Now().UnixNano())
	slug := fmt.Sprintf("cli-%d", time.Now().UnixNano())
	t.Setenv("SUPERADE_PASSWORD", "cli-e2e-passphrase-9")

	// 1) 首启 + 登录都走 CLI，凭据落登录态文件。
	if code, out, _ := cliRun(t, "init", "--email", email, "--name", "Owner",
		"--workspace", slug, "--workspace-name", "CLI 空间"); code != 0 {
		t.Fatalf("init exit=%d out=%s", code, out)
	}
	if code, out, _ := cliRun(t, "login", "--email", email); code != 0 {
		t.Fatalf("login exit=%d out=%s", code, out)
	}
	rawCreds, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".superade", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var creds savedCreds
	if err := json.Unmarshal(rawCreds, &creds); err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken == "" || creds.WorkspaceID == "" {
		t.Fatalf("creds = %+v", creds)
	}
	userTok, wsID := creds.AccessToken, creds.WorkspaceID

	// 2) fixture 数据（agent 与 online runtime 直接落行，与 handler 测试同款）。
	agentID := "agt_cli_" + fmt.Sprint(time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO agent (id, workspace_id, name) VALUES ($1,$2,$3)`,
		agentID, wsID, "Ada"); err != nil {
		t.Fatal(err)
	}
	rtID := "rt_cli_" + fmt.Sprint(time.Now().UnixNano())
	if _, err := pool.Exec(ctx,
		`INSERT INTO runtime (id, workspace_id, name, status) VALUES ($1,$2,$3,'online')`,
		rtID, wsID, rtID); err != nil {
		t.Fatal(err)
	}
	proj := mustAPI(t, "POST", srv.URL+"/api/v1/projects", userTok, wsID, map[string]any{"name": "对账-cli"})
	projID, _ := proj["id"].(string)

	// 3) CLI 建需求（多行走 --description-file，ci_mode=none 走人审降级）。
	descFile := filepath.Join(t.TempDir(), "desc.md")
	if err := os.WriteFile(descFile, []byte("背景：月结对账\n\n要求：金额对平\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cliRun(t, "issue", "create", "--title", "导出月结对账单",
		"--description-file", descFile, "--project", projID,
		"--acceptance", "CSV 金额对平", "--ci-mode", "none")
	if code != 0 {
		t.Fatalf("issue create exit=%d out=%s", code, out)
	}
	issData := parseOK(t, out)
	issID, _ := issData["id"].(string)
	if issID == "" || issData["ci_mode"] != "none" {
		t.Fatalf("issue = %v", issData)
	}

	// issue show / list 读回。
	code, out, _ = cliRun(t, "issue", "show", issID)
	if code != 0 || parseOK(t, out)["title"] != "导出月结对账单" {
		t.Fatalf("issue show exit=%d out=%s", code, out)
	}
	code, out, _ = cliRun(t, "issue", "list", "--project", projID)
	if code != 0 {
		t.Fatalf("issue list exit=%d", code)
	}
	if items := parseOK(t, out)["items"].([]any); len(items) != 1 {
		t.Fatalf("issue list items = %v", items)
	}

	// 4) 评论 assign 意图触发 run（真实触发链，不是手工插 run）。
	cm := mustAPI(t, "POST", srv.URL+"/api/v1/issues/"+issID+"/comments", userTok, wsID, map[string]any{
		"content": "交给 Ada", "intent": "assign",
		"mentions": []any{map[string]any{"kind": "agent", "id": agentID}},
	})
	runs, _ := cm["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("comment trigger runs = %v", cm)
	}
	runID, _ := runs[0].(map[string]any)["id"].(string)

	// 5) CLI 可见 queued run。
	code, out, _ = cliRun(t, "run", "list", "--issue", issID)
	if code != 0 {
		t.Fatalf("run list exit=%d out=%s", code, out)
	}
	items := parseOK(t, out)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["state"] != "queued" {
		t.Fatalf("run list = %v", items)
	}
	code, out, _ = cliRun(t, "run", "show", runID)
	if code != 0 || parseOK(t, out)["id"] != runID {
		t.Fatalf("run show exit=%d out=%s", code, out)
	}

	// 6) 模拟 daemon：agent token 认领并带证据进 review。
	agentTok := mustAPI(t, "POST", srv.URL+"/api/v1/agents/"+agentID+"/tokens", userTok, wsID,
		map[string]any{"ttl_seconds": 600})["access_token"].(string)
	claim := mustAPI(t, "POST", srv.URL+"/api/v1/runs/"+runID+"/claim", agentTok, wsID,
		map[string]any{"runtime_id": rtID})
	epoch := claim["lease_epoch"].(float64)
	step := func(body map[string]any) map[string]any {
		return mustAPI(t, "POST", srv.URL+"/api/v1/runs/"+runID+"/transitions", agentTok, wsID, body)
	}
	step(map[string]any{"to": "preparing", "lease_epoch": epoch})
	step(map[string]any{"to": "working", "lease_epoch": epoch})
	rv := step(map[string]any{"to": "review", "lease_epoch": epoch, "evidence": map[string]any{
		"head_sha": "sha-e2e", "test_cmd": "go test ./...", "test_exit": 0,
		"has_test": true, "log_hash": "sha256:e2e", "summary": "ok",
	}})
	if rv["state"] != "review" {
		t.Fatalf("review transition = %v", rv)
	}

	// 7) CLI review list 能看到待评审；打回必须先有原因。
	code, out, _ = cliRun(t, "review", "list")
	if code != 0 {
		t.Fatalf("review list exit=%d out=%s", code, out)
	}
	rl := parseOK(t, out)["items"].([]any)
	if len(rl) != 1 || rl[0].(map[string]any)["id"] != runID {
		t.Fatalf("review list = %v", rl)
	}
	if code, out, _ = cliRun(t, "review", "reject", runID); code != exitUsage {
		t.Fatalf("reject without reason exit=%d out=%s", code, out)
	}

	// 8) agent token 走 CLI 打回 → 服务端 user-only 强制 403，CLI 如实透出。
	t.Setenv("SUPERADE_TOKEN", agentTok)
	code, out, _ = cliRun(t, "review", "reject", runID, "--reason", "越权尝试")
	if code != exitFailure {
		t.Fatalf("agent reject exit=%d, want 1; out=%s", code, out)
	}
	if ec, _, _ := parseErr(t, out); ec != "forbidden" {
		t.Fatalf("agent reject code = %s, want forbidden", ec)
	}
	t.Setenv("SUPERADE_TOKEN", "")

	// 9) 人打回（带原因）→ 再队列，attempt 递增（创建时 0，reject 返工 +1）。
	code, out, _ = cliRun(t, "review", "reject", runID, "--reason", "缺回归测试，补上再提审")
	if code != 0 {
		t.Fatalf("review reject exit=%d out=%s", code, out)
	}
	rj := parseOK(t, out)
	if rj["state"] != "queued" || rj["attempt"].(float64) != 1 {
		t.Fatalf("after reject = %v", rj)
	}
	// 打回后不再出现在待评审清单。
	code, out, _ = cliRun(t, "review", "list")
	if code != 0 || len(parseOK(t, out)["items"].([]any)) != 0 {
		t.Fatalf("review list after reject = %s", out)
	}
	// 对已出 review 的 run 再评审 → 服务端 409，CLI 透出 not_in_review。
	code, out, _ = cliRun(t, "review", "approve", runID)
	if code != exitFailure {
		t.Fatalf("approve outside review exit=%d", code)
	}
	if ec, _, _ := parseErr(t, out); ec != "not_in_review" {
		t.Fatalf("approve outside review code = %s, want not_in_review", ec)
	}

	// 10) 转录回放可读。
	code, out, _ = cliRun(t, "run", "log", runID)
	if code != 0 {
		t.Fatalf("run log exit=%d out=%s", code, out)
	}
	if _, hasItems := parseOK(t, out)["items"]; !hasItems {
		t.Fatalf("run log payload = %s", out)
	}

	// 11) doctor 四查在真环境全过（runtime 已 online；harness 枚举项 pass/info 均不计失败）。
	code, out, _ = cliRun(t, "doctor")
	if code != 0 {
		t.Fatalf("doctor exit=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"status": "pass"`) || strings.Contains(out, `"status": "fail"`) {
		t.Fatalf("doctor = %s", out)
	}
	if !strings.Contains(out, `"name": "harness"`) || !strings.Contains(out, `"qwen-code"`) {
		t.Fatalf("doctor 缺 harness 枚举（MISON-31）: %s", out)
	}
}

// TestCLISampleEndToEnd 钉住 `superade sample`（MISON-19）：init/login 后经 CLI
// 一键建示例项目，命令面输出统一 ok 包络（project + 3 issues），再 list 读回可见。
func TestCLISampleEndToEnd(t *testing.T) {
	srv, _ := newRealServer(t)
	cliEnv(t, srv.URL, "", "")
	email := fmt.Sprintf("sowner-%d@local.test", time.Now().UnixNano())
	slug := fmt.Sprintf("sample-%d", time.Now().UnixNano())
	// 哑测试口令：一次性 schema 内的夹具，由本测试的 email 派生（值侧无字符串
	// 字面量——GitGuardian 的 Generic Password 会误报测试常量，真实凭据策略见
	// AGENTS §7；此处不存在任何可外泄凭据）。
	pw := strings.ReplaceAll(email, "@", "-")
	t.Setenv("SUPERADE_PASSWORD", pw)

	if code, out, _ := cliRun(t, "init", "--email", email, "--name", "Owner",
		"--workspace", slug, "--workspace-name", "样例空间"); code != 0 {
		t.Fatalf("init exit=%d out=%s", code, out)
	}
	if code, out, _ := cliRun(t, "login", "--email", email); code != 0 {
		t.Fatalf("login exit=%d out=%s", code, out)
	}

	// 一键建示例项目（走 POST /projects/sample）。
	code, out, _ := cliRun(t, "sample")
	if code != 0 {
		t.Fatalf("sample exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	proj, _ := data["project"].(map[string]any)
	issues, _ := data["issues"].([]any)
	projID, _ := proj["id"].(string)
	if projID == "" || proj["slug"] != "sample-project" {
		t.Fatalf("sample project = %+v", proj)
	}
	if len(issues) != 3 {
		t.Fatalf("样例需求数 = %d, want 3", len(issues))
	}
	// 每条样例需求带验收清单与意图示例（agent-first：新人读得懂闭环）。
	for _, raw := range issues {
		it := raw.(map[string]any)
		iss, _ := it["issue"].(map[string]any)
		acc, _ := iss["acceptance"].(string)
		if !strings.HasPrefix(strings.TrimSpace(acc), "- [ ]") {
			t.Fatalf("样例验收非清单: %q", acc)
		}
	}

	// CLI issue list 读回这 3 条（同 project_id 过滤）。
	code, out, _ = cliRun(t, "issue", "list", "--project", projID)
	if code != 0 {
		t.Fatalf("issue list exit=%d out=%s", code, out)
	}
	if items := parseOK(t, out)["items"].([]any); len(items) != 3 {
		t.Fatalf("issue list items = %d, want 3", len(items))
	}

	// text 输出也不报错（agent-first 双格式契约）。
	if code, _, _ := cliRun(t, "sample", "--output", "text"); code != 0 {
		t.Fatalf("sample --output text exit=%d", code)
	}
}
