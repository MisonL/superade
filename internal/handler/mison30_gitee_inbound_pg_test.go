package handler_test

// MISON-30：Gitee 注册链路 + 入站验签的集成验收（与 mison12 的 gitlab 骨架同构）：
//   - POST /repos/{id}/verify 对 host_kind=gitee 生效：仓库校验（真 Gitee 客户端打
//     httptest 假 v5 端点）、repo_webhook 行按 Gitee 原生协议配置、自动建签名模式 hook；
//   - 伪造签名 / 时间窗外重放 / 重复投递被拒（401/duplicate）且写事件脊柱；
//   - 事件 allowlist 与外部身份映射复用入站三要件管道（canonical push/merge_request、
//     sender.login -> external_identity / pending_claim）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
	"github.com/superade/superade/migrations"
)

// fakeGiteeAPI 记录 verify 出站调用（Ping/GET hooks/POST hooks），并给仓库详情返回 200。
type fakeGiteeAPI struct {
	mu       sync.Mutex
	hookReqs []url.Values // POST/PATCH 表单
	pings    int
}

func (a *fakeGiteeAPI) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v5/repos/acme/app":
			a.pings++
			_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "acme/app"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v5/repos/acme/app/hooks":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v5/repos/acme/app/hooks":
			_ = r.ParseForm()
			a.hookReqs = append(a.hookReqs, r.PostForm)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
		default:
			w.WriteHeader(404)
		}
	}
}

func (a *fakeGiteeAPI) snapshot() (hookReqs []url.Values, pings int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]url.Values, len(a.hookReqs))
	for i, v := range a.hookReqs {
		out[i] = v
	}
	return out, a.pings
}

type fixtureGitee struct {
	*fixture
	api     *fakeGiteeAPI
	apiBase string
	env     *crypto.Envelope
}

func newFixtureGitee(t *testing.T, webhookBase string) *fixtureGitee {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("m30test_%d", time.Now().UnixNano())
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
		t.Fatalf("migrate: %v", err)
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
	m := observability.NewMetrics()
	chain := &audit.Appender{Key: []byte(strings.Repeat("C", 32)), OnAppend: m.ObserveAuditAppend}
	idsvc, err := identity.NewService(identity.Deps{Pool: pool, Issuer: iss, Envelope: env, Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	gate := authz.RBAC{}
	ov, err := service.NewOverride(pool, gate, chain)
	if err != nil {
		t.Fatal(err)
	}
	api := &fakeGiteeAPI{}
	apiSrv := httptest.NewServer(api.handler())
	t.Cleanup(apiSrv.Close)
	domain, err := service.New(pool, chain, service.Options{
		Steer:          handler.NewDaemonHub(nil),
		VCS:            vcs.NewRouter(nil, &vcs.Gitee{HTTP: apiSrv.Client()}),
		Secrets:        &service.EnvelopeSecrets{Env: env},
		WebhookBaseURL: webhookBase,
		Metrics:        m,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := handler.New(handler.Deps{Identity: idsvc, Issuer: iss, Gate: gate, Override: ov, Domain: domain, Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(observability.Wrap(mux, m))
	t.Cleanup(srv.Close)
	base := &fixture{t: t, srv: srv, pool: pool, iss: iss, chain: chain, q: sqlc.New(pool), h: h, metrics: m}
	return &fixtureGitee{fixture: base, api: api, apiBase: apiSrv.URL, env: env}
}

// seedGiteeRepo 铺一条 host_kind=gitee 的仓库（API 根指向假端点）。
func (f *fixtureGitee) seedGiteeRepo(wsID, id, apiBase string) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch)
		 VALUES ($1,$2,'gitee',$3,$4,'main')`, id, wsID, "acme/app", apiBase+"/acme/app.git")
	if err != nil {
		f.t.Fatalf("seed gitee repo: %v", err)
	}
}

// giteeHookCall 按 Gitee 原生投递形状发一次回调（签名模式）。
func (f *fixtureGitee) giteeHookCall(repoID, secret, event, tsMS string, body map[string]any, override map[string]string) envResp {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", f.srv.URL+"/api/v1/repos/"+repoID+"/webhook", strings.NewReader(string(raw)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitee-Event", event)
	req.Header.Set("X-Gitee-Timestamp", tsMS)
	req.Header.Set("X-Gitee-Token", vcs.GiteeSignature(secret, tsMS))
	for k, v := range override {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := envResp{Status: resp.StatusCode}
	var envelope struct {
		Data  map[string]any `json:"data"`
		Error *envError      `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&envelope)
	out.Data = envelope.Data
	out.Err = envelope.Error
	return out
}

func giteeNowMS() string { return strconv.FormatInt(time.Now().UnixMilli(), 10) }

func (f *fixtureGitee) countRuns(wsID string) int64 {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM run WHERE workspace_id=$1`, wsID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestGiteeRepoVerifyAndInbound(t *testing.T) {
	f := newFixtureGitee(t, "http://server.local")
	owner, _, wsID := f.bootstrap("ge@corp.cn", "geews")
	f.seedGiteeRepo(wsID, "repo-ge", f.apiBase)

	// —— verify：Gitee 仓库校验 + 按原生协议落 webhook 配置 + 自动建签名模式 hook ——
	r := f.call("POST", "/api/v1/repos/repo-ge/verify", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["token_verified"] != true || r.Data["vcs"] != "gitee" {
		t.Fatalf("verify = %v", r.Data)
	}
	hook, _ := r.Data["webhook"].(map[string]any)
	if hook == nil || hook["configured"] != true || hook["sign_algo"] != vcs.GiteeSignAlgo {
		t.Fatalf("hook cfg = %v", r.Data)
	}
	reqs, pings := f.api.snapshot()
	if pings == 0 {
		t.Fatal("verify 没有对 gitee 侧做仓库校验")
	}
	if len(reqs) != 1 {
		t.Fatalf("应自动创建一次 hook: %v", reqs)
	}
	form := reqs[0]
	if form.Get("url") != "http://server.local/api/v1/repos/repo-ge/webhook" ||
		form.Get("encryption_type") != "1" || form.Get("push_events") != "true" ||
		form.Get("merge_requests_events") != "true" || form.Get("password") == "" {
		t.Fatalf("hook 创建表单 = %v", form)
	}
	secret := form.Get("password")

	row, err := f.q.GetRepoWebhookByRepo(context.Background(), "repo-ge")
	if err != nil {
		t.Fatalf("repo_webhook 行缺失: %v", err)
	}
	if row.SignAlgo != vcs.GiteeSignAlgo || !strings.EqualFold(row.HeaderName, "X-Gitee-Token") {
		t.Fatalf("repo_webhook = %+v（gitee 仓库必须按原生验签配置）", row)
	}

	body := func(action string) map[string]any {
		return map[string]any{"hook_name": "merge_request_hooks", "action": action}
	}

	// (1) 合法签名 -> accepted（machine 身份）
	got := f.giteeHookCall("repo-ge", secret, "Merge Request Hook", giteeNowMS(), body("open"), nil)
	if got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("valid gitee hook = %+v", got)
	}

	// (2) 伪造签名 -> 401（三要件 (a) 对 gitee 分支同样成立）
	got = f.giteeHookCall("repo-ge", "wrong-secret", "Merge Request Hook", giteeNowMS(), body("a2"), nil)
	if got.Status != 401 || got.Data["error"] != "signature_invalid" {
		t.Fatalf("forged sig = %+v", got)
	}

	// (3) 时间窗外重放 -> 401 timestamp_stale（±300s，比 Gitee 自身 1h 更严）
	stale := strconv.FormatInt(time.Now().Add(-10*time.Minute).UnixMilli(), 10)
	got = f.giteeHookCall("repo-ge", secret, "Merge Request Hook", stale, body("a3"), nil)
	if got.Status != 401 || got.Data["error"] != "timestamp_stale" {
		t.Fatalf("stale replay = %+v", got)
	}

	// (4) 完全相同投递重传 -> duplicate（事件去重，不重复留痕为 accept）
	got = f.giteeHookCall("repo-ge", secret, "Merge Request Hook", giteeNowMS(), body("open"), nil)
	if got.Status != 200 || got.Data["status"] != "duplicate" {
		t.Fatalf("dup delivery = %+v", got)
	}

	// (5) 官方 urlEncode 变体签名 -> 接受（文档 Step3；签名与时间戳配对）。
	ts := giteeNowMS()
	got = f.giteeHookCall("repo-ge", secret, "Merge Request Hook", ts, body("a5"),
		map[string]string{"X-Gitee-Token": url.QueryEscape(vcs.GiteeSignature(secret, ts))})
	if got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("urlencoded sig = %+v", got)
	}

	// (6) allowlist 外事件（评论钩子）-> dropped 202
	got = f.giteeHookCall("repo-ge", secret, "Note Hook", giteeNowMS(),
		map[string]any{"hook_name": "note_hooks"}, nil)
	if got.Status != 202 || got.Data["status"] != "dropped" {
		t.Fatalf("note hook = %+v", got)
	}

	// (7) 外部身份未绑定 -> pending_claim 且不起 run；绑定后 -> accepted。
	before := f.countRuns(wsID)
	got = f.giteeHookCall("repo-ge", secret, "Push Hook", giteeNowMS(),
		map[string]any{"hook_name": "push_hooks", "ref": "refs/heads/main",
			"sender": map[string]any{"login": "zhang-san"}}, nil)
	if got.Status != 202 || got.Data["status"] != "pending_claim" {
		t.Fatalf("unbound sender = %+v", got)
	}
	if f.countRuns(wsID) != before {
		t.Fatal("未绑定外部身份不得起 run")
	}
	u := mapOf(f.call("GET", "/api/v1/auth/me", owner, wsID, nil).Data["user"])["id"].(string)
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO external_identity (id, workspace_id, provider, external_user_id, user_id, verified_at)
		 VALUES ('ei-ge',$1,'gitee','zhang-san',$2,now())`, wsID, u); err != nil {
		t.Fatal(err)
	}
	got = f.giteeHookCall("repo-ge", secret, "Push Hook", giteeNowMS(),
		map[string]any{"hook_name": "push_hooks", "ref": "refs/heads/dev",
			"sender": map[string]any{"login": "zhang-san"}}, nil)
	if got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("bound sender = %+v", got)
	}

	// (8) 审计链自洽且关键判定均留痕。
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	verbs := map[string]int{}
	for _, e := range events {
		verbs[e.Verb]++
	}
	for _, v := range []string{"repo.verify", "inbound.accept", "inbound.reject", "inbound.dropped", "inbound.pending_claim"} {
		if verbs[v] == 0 {
			t.Fatalf("缺审计动词 %s: %v", v, verbs)
		}
	}
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
}

// TestGiteeInboundUnknownSignAlgoRejected 覆盖 sign_algo 词表外（如手工伪造的行）：
// 必须显式拒绝，不落到 hmac-sha256 或 gitee 任一支路放行。
func TestGiteeInboundUnknownSignAlgoRejected(t *testing.T) {
	// 同库不同配置保护：sign_algo 词表外（如伪造行）必须拒绝而不是放行。
	f := newFixtureGitee(t, "")
	owner, _, wsID := f.bootstrap("gx@corp.cn", "gxxws")
	f.seedGiteeRepo(wsID, "repo-bad", f.apiBase)
	r := f.call("POST", "/api/v1/repos/repo-bad/verify", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE repo_webhook SET sign_algo='md5-ish' WHERE repo_id='repo-bad'`); err != nil {
		t.Fatal(err)
	}
	got := f.giteeHookCall("repo-bad", "s", "Merge Request Hook", giteeNowMS(), map[string]any{"hook_name": "merge_request_hooks"}, nil)
	if got.Status != 401 || got.Data["error"] != "unsupported_sign_algo" {
		t.Fatalf("unknown sign_algo = %+v", got)
	}
}
