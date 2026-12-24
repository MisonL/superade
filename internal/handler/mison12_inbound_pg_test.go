package handler_test

// MISON-12：入站回调三要件、端点白名单默认拒绝、看板/成本与 PR diff 的集成验收。
// 跑在真实 PG（CI postgres:17 / 本地 docker）上，vcs 用 httptest 之外的最小替身，
// 三要件的安全语义（验签/时间窗/去重/allowlist/身份映射/审计链）全部走真代码。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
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
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
	"github.com/superade/superade/migrations"
)

// fakeVCS12 实现主 Client + verify/diff 三个可选能力，行为可编程。
type fakeVCS12 struct {
	pingErr    error
	hookURL    string
	hookSecret string
	files      []vcs.DiffFile
	withDiff   bool
}

func (f *fakeVCS12) PipelineForSHA(context.Context, vcs.RepoRef, string) (vcs.Pipeline, error) {
	return vcs.Pipeline{}, vcs.ErrPipelineNotFound
}
func (f *fakeVCS12) MergeRequestForIID(context.Context, vcs.RepoRef, int64) (vcs.MergeRequest, error) {
	return vcs.MergeRequest{}, vcs.ErrMergeRequestNotFound
}
func (f *fakeVCS12) MergeMergeRequest(context.Context, vcs.RepoRef, int64, string) error { return nil }
func (f *fakeVCS12) Ping(context.Context, vcs.RepoRef) error                             { return f.pingErr }
func (f *fakeVCS12) EnsureWebhook(_ context.Context, _ vcs.RepoRef, hookURL, secret string) error {
	f.hookURL, f.hookSecret = hookURL, secret
	return nil
}
func (f *fakeVCS12) MergeRequestDiff(context.Context, vcs.RepoRef, int64) ([]vcs.DiffFile, error) {
	return f.files, nil
}

type fixture12 struct {
	*fixture
	fake *fakeVCS12
	env  *crypto.Envelope
}

func newFixture12(t *testing.T, webhookBase string) *fixture12 {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("m12test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	cfgp, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfgp.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfgp)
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
	fake := &fakeVCS12{withDiff: true, files: []vcs.DiffFile{{Path: "a.go", Diff: "@@ +x"}}}
	domain, err := service.New(pool, chain, service.Options{
		Steer:          handler.NewDaemonHub(nil),
		VCS:            fake,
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
	// 借用基础 fixture 的 call 需要 srv/fixture 字段一致。
	return &fixture12{fixture: base, fake: fake, env: env}
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; PostgreSQL-backed test skipped")
	}
	return dsn
}

// signEvent 按三要件契约构造签名头。
func signEvent(secret, ts, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "." + body))
	return hex.EncodeToString(m.Sum(nil))
}

func (f *fixture12) webhookCall(repoID, secret, eventID, ts string, body map[string]any, hdrOverride map[string]string) envResp {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", f.srv.URL+"/api/v1/repos/"+repoID+"/webhook", strings.NewReader(string(raw)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Superade-Signature", "sha256="+signEvent(secret, ts, string(raw)))
	req.Header.Set("X-Event-Timestamp", ts)
	req.Header.Set("X-Event-Id", eventID)
	for k, v := range hdrOverride {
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

func (f *fixture12) seedRepo(wsID, id string) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch)
		 VALUES ($1,$2,'gitlab',$3,$4,'main')`, id, wsID, "grp/"+id, "http://gitlab.local/grp/"+id+".git")
	if err != nil {
		f.t.Fatalf("seed repo: %v", err)
	}
}

func (f *fixture12) countPending(wsID, extID string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pending_claim WHERE workspace_id=$1 AND external_user_id=$2`, wsID, extID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestInboundCallbackThreeRequirements(t *testing.T) {
	f := newFixture12(t, "http://server.local")
	owner, _, wsID := f.bootstrap("sec@corp.cn", "cbws")
	f.seedRepo(wsID, "repo1")

	// —— verify：token 校验 + webhook 密钥落库 + 自动配 hook ——
	r := f.call("POST", "/api/v1/repos/repo1/verify", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["token_verified"] != true {
		t.Fatalf("verify = %v", r.Data)
	}
	hook, _ := r.Data["webhook"].(map[string]any)
	if hook == nil || hook["configured"] != true {
		t.Fatalf("hook = %v", r.Data)
	}
	if f.fake.hookURL != "http://server.local/api/v1/repos/repo1/webhook" || f.fake.hookSecret == "" {
		t.Fatalf("fake got url=%q secret set=%v", f.fake.hookURL, f.fake.hookSecret != "")
	}
	secret := f.fake.hookSecret
	now := func() string { return strconv.FormatInt(time.Now().Unix(), 10) }
	ev := func(name string, extra map[string]any) map[string]any {
		m := map[string]any{"event": name}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	// (1) 合法签名 -> accepted
	got := f.webhookCall("repo1", secret, "ev-1", now(), ev("pipeline", nil), nil)
	if got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("valid event = %+v", got)
	}

	// (2) 伪造签名 -> 401 且事件脊柱有 inbound.reject
	got = f.webhookCall("repo1", "wrong-secret", "ev-2", now(), ev("pipeline", nil), nil)
	if got.Status != 401 || got.Data["error"] != "signature_invalid" {
		t.Fatalf("forged sig = %+v", got)
	}

	// (3) 时间窗外（重放）-> 401 timestamp_stale
	old := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	got = f.webhookCall("repo1", secret, "ev-3", old, ev("pipeline", nil), nil)
	if got.Status != 401 || got.Data["error"] != "timestamp_stale" {
		t.Fatalf("stale ts = %+v", got)
	}

	// (4) 同 event_id 重投 -> duplicate（幂等）
	got = f.webhookCall("repo1", secret, "ev-1", now(), ev("pipeline", nil), nil)
	if got.Status != 200 || got.Data["status"] != "duplicate" {
		t.Fatalf("replay dedup = %+v", got)
	}

	// (5) allowlist 外事件 -> dropped（未知丢弃并记事件）
	got = f.webhookCall("repo1", secret, "ev-5", now(), ev("wiki_page", nil), nil)
	if got.Status != 202 || got.Data["status"] != "dropped" {
		t.Fatalf("unknown event = %+v", got)
	}

	// (6) 外部身份未绑定 -> pending_claim 且不起了任何 run
	before := f.countRuns(wsID)
	got = f.webhookCall("repo1", secret, "ev-6", now(), ev("merge_request", map[string]any{"external_user_id": "ext-gl-42"}), nil)
	if got.Status != 202 || got.Data["status"] != "pending_claim" {
		t.Fatalf("unbound identity = %+v", got)
	}
	if f.countPending(wsID, "ext-gl-42") != 1 {
		t.Fatal("pending_claim row missing or duplicated")
	}
	if f.countRuns(wsID) != before {
		t.Fatal("unbound external identity must not enqueue runs")
	}
	// 再来一发同外部身份：不堆认领行。
	got = f.webhookCall("repo1", secret, "ev-7", now(), ev("merge_request", map[string]any{"external_user_id": "ext-gl-42"}), nil)
	if got.Status != 202 {
		t.Fatalf("second unbound = %+v", got)
	}
	if f.countPending(wsID, "ext-gl-42") != 1 {
		t.Fatal("pending_claim duplicated")
	}

	// (7) 绑定外部身份后 -> accepted 且 identity=bound
	u := mapOf(f.call("GET", "/api/v1/auth/me", owner, wsID, nil).Data["user"])["id"].(string)
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO external_identity (id, workspace_id, provider, external_user_id, user_id, verified_at)
		 VALUES ('ei1',$1,'gitlab','ext-gl-42',$2,now())`, wsID, u); err != nil {
		t.Fatal(err)
	}
	got = f.webhookCall("repo1", secret, "ev-8", now(), ev("merge_request", map[string]any{"external_user_id": "ext-gl-42"}), nil)
	if got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("bound identity = %+v", got)
	}

	// (8) 审计链：接受/拒绝都留痕且全链自洽。
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	verbs := map[string]int{}
	for _, e := range events {
		verbs[e.Verb]++
	}
	for _, v := range []string{"inbound.accept", "inbound.reject", "inbound.dropped", "inbound.pending_claim", "repo.verify"} {
		if verbs[v] == 0 {
			t.Fatalf("missing audit verb %s in %v", v, verbs)
		}
	}
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify after inbound: %v", err)
	}

	// (9) 端点白名单默认拒绝：catch-all 与错误方法。
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/repos/repo1/webhook"},
		{"PUT", "/api/v1/repos/repo1/webhook"},
		{"POST", "/api/v1/repos/repo1/hooks"},
		{"GET", "/api/v1/integrations/gitlab"},
		{"POST", "/api/v1/integrations/gitlab/events/extra"},
	} {
		req, _ := http.NewRequest(c.method, f.srv.URL+c.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("default-deny %s %s = %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}

	// (10) 未配置 webhook 的仓库：拒绝且不伪通过。
	f.seedRepo(wsID, "repo-nohook")
	nohook := f.rawPost("/api/v1/repos/repo-nohook/webhook",
		map[string]string{"X-Superade-Signature": "sha256=deadbeef", "X-Event-Timestamp": now()}, `{"event":"push"}`)
	if nohook.Status != 401 {
		t.Fatalf("unconfigured webhook repo = %+v, want 401", nohook)
	}

	// (11) integration 通道：provider 无密钥 -> 拒绝；有密钥 -> 走全套。
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO integration (id, workspace_id, provider, config)
		 VALUES ('int1',$1,'feishu','{"event_kinds":["message"}]'::jsonb)`, wsID); err == nil {
		t.Fatal("bad json should have failed")
	}
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO integration (id, workspace_id, provider, config, header_name)
		 VALUES ('int1',$1,'feishu','{"event_kinds":["message_received"]}','x-signature')`, wsID); err != nil {
		t.Fatal(err)
	}
	noSec := f.rawPost("/api/v1/integrations/feishu/events",
		map[string]string{"X-Signature": "sha256=whatever", "X-Event-Timestamp": now()}, `{"event":"message_received"}`)
	if noSec.Status != 401 || noSec.Data["error"] != "secret_missing" {
		t.Fatalf("integration without secret = %+v", noSec)
	}
	// 用 service 的密钥路径给 integration 配密钥。
	secID := f.sealSecret(t, wsID, "integration:feishu", "topsecret")
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE integration SET secret_ref=$2 WHERE id=$1`, "int1", secID); err != nil {
		t.Fatalf("update integration: %v (secID=%q)", err, secID)
	}
	raw := `{"event":"message_received"}`
	ts := now()
	oks := f.rawPost("/api/v1/integrations/feishu/events", map[string]string{
		"X-Signature":       "sha256=" + signEvent("topsecret", ts, raw),
		"X-Event-Timestamp": ts,
		"X-Event-Id":        "feishu-ev-1",
	}, raw)
	if oks.Status != 200 || oks.Data["status"] != "accepted" {
		t.Fatalf("integration accepted = %+v", oks)
	}
}

func (f *fixture12) rawPost(path string, headers map[string]string, body string) envResp {
	f.t.Helper()
	req, err := http.NewRequest("POST", f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	out := envResp{Status: resp.StatusCode}
	if json.Unmarshal(raw, &envelope) == nil && envelope.Data != nil {
		out.Data = envelope.Data
	} else {
		var flat map[string]any
		_ = json.Unmarshal(raw, &flat) // 错误体是扁平的 {error, message}
		out.Data = flat
	}
	return out
}

func (f *fixture12) countRuns(wsID string) int64 {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM run WHERE workspace_id=$1`, wsID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture12) sealSecret(t *testing.T, wsID, name, plaintext string) string {
	t.Helper()
	// 与 service 相同路径：encryption_key + CreateSecret（走 handler 背后的同一个 pool）。
	keyID := "ek12_" + name
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO encryption_key (id, provider, key_version, alg, active)
		 VALUES ($1,'local_file',9,'AES-256-GCM',true) ON CONFLICT DO NOTHING`, keyID); err != nil {
		t.Fatal(err)
	}
	ct, err := f.env.Encrypt(keyID, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	secID := "sec_" + name
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO secret (id, workspace_id, name, ciphertext, key_id, scope)
		 VALUES ($1,$2,$3,$4,$5,'integration')`, secID, wsID, name, ct, keyID); err != nil {
		t.Fatal(err)
	}
	return secID
}
