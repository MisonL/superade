package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

// fixture 是带真实 PostgreSQL 的整站测试台（CI postgres:17 service；本地 docker）。
type fixture struct {
	t       *testing.T
	srv     *httptest.Server
	pool    *pgxpool.Pool
	iss     *identity.TokenIssuer
	chain   *audit.Appender
	q       *sqlc.Queries
	h       *handler.Handler
	metrics *observability.Metrics
}

type envError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

type envResp struct {
	Status int
	Data   map[string]any
	Err    *envError
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; skipping PostgreSQL e2e (CI runs it on postgres:17)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("identest_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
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

	f := &fixture{t: t, pool: pool, q: sqlc.New(pool)}
	f.iss, err = identity.NewTokenIssuer([]byte(strings.Repeat("J", 32)))
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	f.metrics = observability.NewMetrics()
	f.chain = &audit.Appender{Key: []byte(strings.Repeat("C", 32)), OnAppend: f.metrics.ObserveAuditAppend}
	idsvc, err := identity.NewService(identity.Deps{Pool: pool, Issuer: f.iss, Envelope: env, Chain: f.chain})
	if err != nil {
		t.Fatal(err)
	}
	gate := authz.RBAC{}
	ov, err := service.NewOverride(pool, gate, f.chain)
	if err != nil {
		t.Fatal(err)
	}
	// MISON-8 的领域服务与 M4-C 共用同一 pool / 链密钥 / Gate：整站只有一个授权入口
	// 和一条审计链，测试台也按这个装配，而不是另建一套。
	hub := handler.NewDaemonHub(nil)
	domain, err := service.New(pool, f.chain, service.Options{Steer: hub, RunControl: hub, Metrics: f.metrics})
	if err != nil {
		t.Fatalf("domain service: %v", err)
	}
	hub.SetService(domain)
	// MISON-22：与 main 一样接线 issue_context 回写，测试台与生产的装配形状保持一致。
	ov.SetIssueContextSink(domain)
	f.h, err = handler.New(handler.Deps{Identity: idsvc, Issuer: f.iss, Gate: gate, Override: ov, Domain: domain, Hub: hub, Metrics: f.metrics})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.h.Register(mux)
	// 端点级鉴权的验收探针：done/merge 由 B/E 落地真实实现；
	// 这里用同一 Require 包装验证 enforcement 层对 agent 的拒绝。
	mux.HandleFunc("POST /api/v1/runs/{id}/done", f.h.Require(authz.VerbDone, "run", "", func(w http.ResponseWriter, _ *http.Request, _ context.Context, _ *identity.Principal) {
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/v1/runs/{id}/merge", f.h.Require(authz.VerbMerge, "run", "", func(w http.ResponseWriter, _ *http.Request, _ context.Context, _ *identity.Principal) {
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	// M5-E：测试台与生产 main 同一条中间件链（指标 + request_id）。
	f.srv = httptest.NewServer(observability.Wrap(mux, f.metrics))
	t.Cleanup(f.srv.Close)
	return f
}

// call 发送请求；ws 非空时带 X-Workspace-ID。
func (f *fixture) call(method, path, bearer, ws string, body any) envResp {
	f.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, f.srv.URL+path, rdr)
	if err != nil {
		f.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var e struct {
		Error *envError       `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		f.t.Fatalf("bad envelope from %s %s: %q", method, path, raw)
	}
	out := envResp{Status: resp.StatusCode, Err: e.Error}
	if len(e.Data) > 0 {
		if err := json.Unmarshal(e.Data, &out.Data); err != nil {
			out.Data = map[string]any{"raw": string(e.Data)}
		}
	}
	return out
}

func (f *fixture) mustStatus(r envResp, code int) {
	f.t.Helper()
	if r.Status != code {
		f.t.Fatalf("status = %d (err=%+v), want %d", r.Status, r.Err, code)
	}
}

func bundleOf(r envResp) (access, refresh string) {
	b, _ := r.Data["bundle"].(map[string]any)
	if b == nil {
		return "", ""
	}
	access, _ = b["access_token"].(string)
	refresh, _ = b["refresh_token"].(string)
	return
}

func (f *fixture) bootstrap(email, slug string) (access, refresh, wsID string) {
	f.t.Helper()
	r := f.call("POST", "/api/v1/auth/bootstrap", "", "", map[string]any{
		"email": email, "name": "Test " + slug, "password": "str0ng-passphrase-1",
		"workspace_slug": slug, "workspace_name": slug,
	})
	f.mustStatus(r, http.StatusCreated)
	u := r.Data["workspace"].(map[string]any)
	access, refresh = bundleOf(r)
	return access, refresh, u["workspace_id"].(string)
}

func (f *fixture) login(email string) string {
	f.t.Helper()
	r := f.call("POST", "/api/v1/auth/login", "", "", map[string]any{"email": email, "password": "str0ng-passphrase-1"})
	f.mustStatus(r, http.StatusOK)
	a, _ := bundleOf(r)
	return a
}

// seedAgent 直接落 agent 行（agent CRUD 属 M4-B 范围，测试只做最小 fixture）。
func (f *fixture) seedAgent(wsID, name string) string {
	f.t.Helper()
	id := "agt_" + name
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO agent (id, workspace_id, name) VALUES ($1,$2,$3)`, id, wsID, name)
	if err != nil {
		f.t.Fatalf("seed agent: %v", err)
	}
	return id
}

func (f *fixture) seedRun(wsID, name string) string {
	f.t.Helper()
	ctx := context.Background()
	issueID := "iss_" + name
	runID := "run_" + name
	agentID := f.seedAgent(wsID, "ag-"+name)
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO issue (id, workspace_id, number, title, status) VALUES ($1,$2,1,'t','todo')`, issueID, wsID); err != nil {
		f.t.Fatalf("seed issue: %v", err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key) VALUES ($1,$2,$3,$4,'blocked',$5)`,
		runID, wsID, issueID, agentID, "idem-"+runID); err != nil {
		f.t.Fatalf("seed run: %v", err)
	}
	return runID
}

// ---------------------------------------------------------------- 首启漏斗

func TestBootstrapFunnel(t *testing.T) {
	f := newFixture(t)
	access, refresh, wsID := f.bootstrap("owner@corp.cn", "personal")
	if access == "" || refresh == "" || wsID == "" {
		t.Fatal("bootstrap returned incomplete bundle")
	}
	// 二次 bootstrap 必须 409（首启窗口已关闭）。
	r := f.call("POST", "/api/v1/auth/bootstrap", "", "", map[string]any{
		"email": "evil@corp.cn", "password": "another-passphrase-9", "workspace_slug": "second",
	})
	f.mustStatus(r, http.StatusConflict)

	// me 回源角色。
	r = f.call("GET", "/api/v1/auth/me", access, "", nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["role"] != "owner" {
		t.Fatalf("role = %v, want owner", r.Data["role"])
	}
	m := r.Data["memberships"].([]any)
	if len(m) != 1 || m[0].(map[string]any)["workspace_id"] != wsID {
		t.Fatalf("memberships = %v", m)
	}

	// login 再签一对。
	a2 := f.login("owner@corp.cn")
	if a2 == "" {
		t.Fatal("login failed")
	}
	// 错误口令 401。
	r = f.call("POST", "/api/v1/auth/login", "", "", map[string]any{"email": "owner@corp.cn", "password": "wrong-password-xyz"})
	f.mustStatus(r, http.StatusUnauthorized)

	// refresh 旋转：旧 token 作废；已撤销 token 重放 => 整个 family 撤销。
	r = f.call("POST", "/api/v1/auth/refresh", "", "", map[string]any{"refresh_token": refresh})
	f.mustStatus(r, http.StatusOK)
	_, refresh2 := bundleOf(r)
	r = f.call("POST", "/api/v1/auth/refresh", "", "", map[string]any{"refresh_token": refresh})
	f.mustStatus(r, http.StatusUnauthorized)
	r = f.call("POST", "/api/v1/auth/refresh", "", "", map[string]any{"refresh_token": refresh2})
	f.mustStatus(r, http.StatusUnauthorized) // family 已撤销

	// logout 幂等 + 之后 refresh 拒绝。
	newPair := f.call("POST", "/api/v1/auth/refresh", "", "", map[string]any{"refresh_token": "never-existing"})
	f.mustStatus(newPair, http.StatusUnauthorized)
	access3, refresh3 := bundleOf(f.call("POST", "/api/v1/auth/login", "", "", map[string]any{"email": "owner@corp.cn", "password": "str0ng-passphrase-1"}))
	r = f.call("POST", "/api/v1/auth/logout", access3, "", map[string]any{"refresh_token": refresh3})
	f.mustStatus(r, http.StatusOK)
	r = f.call("POST", "/api/v1/auth/logout", access3, "", map[string]any{"refresh_token": refresh3})
	f.mustStatus(r, http.StatusOK)
	r = f.call("POST", "/api/v1/auth/refresh", "", "", map[string]any{"refresh_token": refresh3})
	f.mustStatus(r, http.StatusUnauthorized)

	// 审计链：bootstrap 事件已入链且自洽。
	n, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0)
	if err != nil {
		t.Fatalf("verify chain: %v", err)
	}
	if n < 2 {
		t.Fatalf("chain has %d events, want >= 2", n)
	}
}

func TestBootstrapValidation(t *testing.T) {
	f := newFixture(t)
	r := f.call("POST", "/api/v1/auth/bootstrap", "", "", map[string]any{
		"email": "not-an-email", "password": "str0ng-passphrase-1", "workspace_slug": "ok-slug",
	})
	f.mustStatus(r, http.StatusBadRequest)
	r = f.call("POST", "/api/v1/auth/bootstrap", "", "", map[string]any{
		"email": "a@b.cn", "password": "short1", "workspace_slug": "ok-slug",
	})
	f.mustStatus(r, http.StatusBadRequest)
}

// ---------------------------------------------------------------- 邀请与成员

func TestInvitationFlow(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o@team.cn", "team")

	// owner/admin 之外不可邀请：先没有其他成员，用 readonly? 先建成员再验。
	r := f.call("POST", "/api/v1/workspaces/"+wsID+"/invitations", owner, "", map[string]any{
		"email": "New.Guy@team.cn", "role": "member",
	})
	f.mustStatus(r, http.StatusCreated)
	token := r.Data["token"].(string)
	if token == "" {
		t.Fatal("invitation token missing")
	}
	// 重复邀请 409。
	r = f.call("POST", "/api/v1/workspaces/"+wsID+"/invitations", owner, "", map[string]any{
		"email": "new.guy@team.cn", "role": "member",
	})
	f.mustStatus(r, http.StatusConflict)
	// owner 角色不可邀请。
	r = f.call("POST", "/api/v1/workspaces/"+wsID+"/invitations", owner, "", map[string]any{
		"email": "boss@team.cn", "role": "owner",
	})
	f.mustStatus(r, http.StatusBadRequest)

	// email 不符拒绝。
	r = f.call("POST", "/api/v1/invitations/"+token+"/accept", "", "", map[string]any{
		"email": "someone.else@team.cn", "password": "member-passphrase-7",
	})
	f.mustStatus(r, http.StatusBadRequest)

	// 正确接受 -> 新账号 + tokens。
	r = f.call("POST", "/api/v1/invitations/"+token+"/accept", "", "", map[string]any{
		"email": "new.guy@team.cn", "name": "New Guy", "password": "member-passphrase-7",
	})
	f.mustStatus(r, http.StatusOK)
	memberAccess, _ := bundleOf(r)
	userID := r.Data["user"].(map[string]any)["id"].(string)
	// accept 直接发的 access 即可用（role=member）。
	r = f.call("GET", "/api/v1/auth/me", memberAccess, "", nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["role"] != "member" {
		t.Fatalf("accepted invitee role = %v, want member", r.Data["role"])
	}

	// token 一次性。
	r = f.call("POST", "/api/v1/invitations/"+token+"/accept", "", "", map[string]any{
		"email": "new.guy@team.cn", "password": "member-passphrase-7",
	})
	f.mustStatus(r, http.StatusNotFound)

	// 新成员登录并按成员读列表。
	acc := f.callLoginFor(t, "new.guy@team.cn", "member-passphrase-7")
	r = f.call("GET", "/api/v1/workspaces/"+wsID+"/members", acc, "", nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["members"].([]any)) != 2 {
		t.Fatalf("want 2 members, got %v", r.Data["members"])
	}

	// 角色提升（owner 操作）；member 本人无 role.manage（每请求回源 DB 角色）。
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+userID, owner, "", map[string]any{"role": "admin"})
	f.mustStatus(r, http.StatusOK)
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+userID, owner, "", map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusOK)
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+userID, acc, "", map[string]any{"role": "admin"})
	f.mustStatus(r, http.StatusForbidden) // 已降回 member，不能再改角色

	// 最后一个 owner 不能自我降级。
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+ownerID(t, f, wsID), owner, "", map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusConflict)
}

func (f *fixture) callLoginFor(t *testing.T, email, pw string) string {
	t.Helper()
	r := f.call("POST", "/api/v1/auth/login", "", "", map[string]any{"email": email, "password": pw})
	if r.Status != http.StatusOK {
		t.Fatalf("login %s: %d %+v", email, r.Status, r.Err)
	}
	a, _ := bundleOf(r)
	return a
}

func ownerID(t *testing.T, f *fixture, wsID string) string {
	t.Helper()
	rows, err := f.q.ListMembershipsByWorkspace(context.Background(), wsID)
	if err != nil || len(rows) == 0 {
		t.Fatalf("memberships: %v", err)
	}
	for _, m := range rows {
		if m.Role == "owner" {
			return m.UserID
		}
	}
	t.Fatal("no owner")
	return ""
}

// ---------------------------------------------------------------- 多租户隔离

func TestTenancyIsolation(t *testing.T) {
	f := newFixture(t)
	ownerA, _, wsA := f.bootstrap("a@x.cn", "ws-a")

	// A 建第二个 workspace（多空间用户）。
	r := f.call("POST", "/api/v1/workspaces", ownerA, "", map[string]any{"slug": "ws-b", "name": "B"})
	f.mustStatus(r, http.StatusCreated)
	wsB := r.Data["workspace_id"].(string)

	// B 用户只进 wsB。
	r = f.call("POST", "/api/v1/workspaces/"+wsB+"/invitations", ownerA, wsB, map[string]any{"email": "b@x.cn", "role": "member"})
	f.mustStatus(r, http.StatusCreated)
	bt := r.Data["token"].(string)
	r = f.call("POST", "/api/v1/invitations/"+bt+"/accept", "", "", map[string]any{"email": "b@x.cn", "password": "bee-passphrase-5"})
	f.mustStatus(r, http.StatusOK)
	bAccess := f.callLoginFor(t, "b@x.cn", "bee-passphrase-5")

	// 跨 workspace 读取被拒（路径式）。
	r = f.call("GET", "/api/v1/workspaces/"+wsA+"/members", bAccess, "", nil)
	f.mustStatus(r, http.StatusForbidden)
	// 跨 workspace 读取被拒（header 式）。
	r = f.call("POST", "/api/v1/workspaces/"+wsA+"/invitations", bAccess, wsA, map[string]any{"email": "c@x.cn", "role": "member"})
	f.mustStatus(r, http.StatusForbidden)
	// 头里塞别人的 workspace（header 作用域端点）。
	r = f.call("POST", "/api/v1/agents/nonexistent/tokens", bAccess, wsA, map[string]any{})
	f.mustStatus(r, http.StatusForbidden)

	// 自己的空间正常。
	r = f.call("GET", "/api/v1/workspaces/"+wsB+"/members", bAccess, wsB, nil)
	f.mustStatus(r, http.StatusOK)

	// 未认证一律 401。
	r = f.call("GET", "/api/v1/workspaces/"+wsB+"/members", "", wsB, nil)
	f.mustStatus(r, http.StatusUnauthorized)
}

// ---------------------------------------------------------------- agent 终态拒绝

// 验收点：agent token 调 done 被拒 403；merge 自 ADR-019 起矩阵对 agent 放开
// （条件收紧在服务层：实现方本人 + CI 可信源 + 验收门，见 mison39 gate 用例），
// 本桩只证明 Require 接线与跨租户拦截仍然成立。
func TestAgentTokenDeniedDoneMerge(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o2@x.cn", "solo")
	agentID := f.seedAgent(wsID, "worker")

	r := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(r, http.StatusOK)
	agentTok := r.Data["access_token"].(string)
	if agentTok == "" {
		t.Fatal("empty agent token")
	}
	r = f.call("POST", "/api/v1/runs/r1/done", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("expected forbidden code on done, got %+v", r.Err)
	}
	// ADR-019：merge 对 agent 开矩阵口（桩路由无服务层判定，直接 200 即接线正确）。
	r = f.call("POST", "/api/v1/runs/r1/merge", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	// 人类 owner 可以（stub 路由 200）。
	r = f.call("POST", "/api/v1/runs/r1/done", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	// agent 跨 workspace 的 token 请求：header 指向他区 => 403（merge 同口径）。
	r = f.call("POST", "/api/v1/runs/r1/done", agentTok, "ws_foreign", nil)
	f.mustStatus(r, http.StatusForbidden)
	r = f.call("POST", "/api/v1/runs/r1/merge", agentTok, "ws_foreign", nil)
	f.mustStatus(r, http.StatusForbidden)

	// 软删 agent 后其 token 立即失效（401）。
	if _, err := f.pool.Exec(context.Background(), `UPDATE agent SET deleted_at = now() WHERE id=$1`, agentID); err != nil {
		t.Fatal(err)
	}
	r = f.call("POST", "/api/v1/runs/r1/done", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusUnauthorized)
}

func (e *envError) Reason() string { return e.Message }

// ---------------------------------------------------------------- human override

// 验收点：override 仅 admin/owner，且审计链留痕可验证。
func TestHumanOverrideAudit(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss@ov.cn", "ov-ws")
	// 拉一个普通成员和一个 admin。
	memberTok := f.inviteAndLogin(owner, wsID, "pleb@ov.cn", "member")
	adminTok := f.inviteAndLogin(owner, wsID, "sec@ov.cn", "admin")
	runID := f.seedRun(wsID, "ovrun")

	// member 越权 => 403。
	r := f.call("POST", "/api/v1/runs/"+runID+"/human-override", memberTok, wsID, map[string]any{"reason": "should fail"})
	f.mustStatus(r, http.StatusForbidden)

	// agent token => 403（override 仅人类）。
	agentID := f.seedAgent(wsID, "ovbot")
	r = f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{})
	f.mustStatus(r, http.StatusOK)
	agentTok := r.Data["access_token"].(string)
	r = f.call("POST", "/api/v1/runs/"+runID+"/human-override", agentTok, wsID, map[string]any{"reason": "bot override"})
	f.mustStatus(r, http.StatusForbidden)

	// 空 reason 拒绝（审计必须说清楚为什么）。
	r = f.call("POST", "/api/v1/runs/"+runID+"/human-override", owner, wsID, map[string]any{"reason": "   "})
	f.mustStatus(r, http.StatusBadRequest)

	// admin 正常 override。
	r = f.call("POST", "/api/v1/runs/"+runID+"/human-override", adminTok, wsID, map[string]any{"reason": "manual review ok", "head_sha": "abc123"})
	f.mustStatus(r, http.StatusOK)
	if r.Data["evidence_verified_by"] != "human_override" {
		t.Fatalf("verified_by = %v", r.Data["evidence_verified_by"])
	}

	// run 行确实更新。
	run, err := f.q.GetRun(context.Background(), sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
	if err != nil || run.EvidenceVerifiedBy == nil || *run.EvidenceVerifiedBy != "human_override" {
		t.Fatalf("run not updated: %+v %v", run, err)
	}
	if run.EvidenceHeadSha == nil || *run.EvidenceHeadSha != "abc123" {
		t.Fatalf("head sha not stored: %+v", run)
	}

	// 审计链留痕 + 全链自洽。
	n, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0)
	if err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != n {
		t.Fatalf("event count mismatch %d != %d", len(events), n)
	}
	found := false
	for _, e := range events {
		if e.Verb == "run.human_override" && e.ActorType == "user" {
			found = true
			if e.Reason == nil || !strings.Contains(*e.Reason, "manual review") {
				t.Fatalf("override event reason = %v", e.Reason)
			}
			var pl map[string]string
			if err := json.Unmarshal(e.Payload, &pl); err != nil || pl["new_verified_by"] != "human_override" {
				t.Fatalf("override payload = %s err=%v", e.Payload, err)
			}
		}
	}
	if !found {
		t.Fatal("no run.human_override audit event found")
	}
}

func (f *fixture) inviteAndLogin(owner, wsID, email, role string) string {
	f.t.Helper()
	r := f.call("POST", "/api/v1/workspaces/"+wsID+"/invitations", owner, "", map[string]any{"email": email, "role": role})
	f.mustStatus(r, http.StatusCreated)
	tok := r.Data["token"].(string)
	pw := "passphrase-for-" + strings.SplitN(email, "@", 2)[0] + "-x"
	r = f.call("POST", "/api/v1/invitations/"+tok+"/accept", "", "", map[string]any{"email": email, "password": pw})
	f.mustStatus(r, http.StatusOK)
	return f.callLoginFor(f.t, email, pw)
}

// ---------------------------------------------------------------- reach 策略

// 验收点：未授权 repo/secret 对 agent 不可达（默认拒绝）。
func TestAgentReachPolicies(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	owner, _, wsID := f.bootstrap("r@reach.cn", "reach-ws")
	_ = owner

	grantAgent := f.seedAgent(wsID, "granted")
	freeAgent := f.seedAgent(wsID, "ungranted")

	if _, err := f.pool.Exec(ctx,
		`INSERT INTO agent_reach_policy (id, workspace_id, agent_id, repo_id, env_scope, allow_commands, deny_commands)
		 VALUES ('rp1',$1,$2,'repo-alpha',NULL,'{go build}','{}')`, wsID, grantAgent); err != nil {
		t.Fatal(err)
	}

	decide := func(agentID, kind, res string) bool {
		d, err := service.ReachDecide(ctx, f.q, authz.Subject{ActorType: "agent", ActorID: agentID, WorkspaceID: wsID}, kind, res)
		if err != nil {
			t.Fatal(err)
		}
		return d.Allowed
	}
	if !decide(grantAgent, "repo", "repo-alpha") {
		t.Fatal("granted repo should be reachable")
	}
	if decide(grantAgent, "repo", "repo-beta") {
		t.Fatal("ungranted repo must be unreachable")
	}
	if decide(freeAgent, "repo", "repo-alpha") {
		t.Fatal("agent with no policy must reach nothing")
	}
	if decide(grantAgent, "secret", "sec-1") {
		t.Fatal("agent without secrets scope must not reach secrets")
	}
	if !decide(grantAgent, "command", "go build") {
		t.Fatal("allowed command should pass")
	}
	if decide(grantAgent, "command", "rm -rf /") {
		t.Fatal("unlisted command must be denied")
	}
}

// ---------------------------------------------------------------- 租户 ctx 缺失

func TestOverrideWithoutWorkspaceCtx(t *testing.T) {
	f := newFixture(t)
	ov, err := service.NewOverride(f.pool, authz.RBAC{}, f.chain)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ov.HumanOverride(context.Background(), authz.Subject{ActorType: "user", ActorID: "u", WorkspaceID: "ws"}, service.OverrideInput{RunID: "r", Reason: "x"})
	if err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("expected tenancy error, got %v", err)
	}
}
