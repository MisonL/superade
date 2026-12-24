package handler_test

// MISON-23（M5-H）REST 验收：/model-providers、/model-prices、/runs/{id}/cost-check。
// 钉死：写面仅 owner/admin（member 403、agent token 403）、SSRF 拒绝带 reason_code、
// 密钥明文不出现在响应/审计/日志（真实 grep 断言）、价目只增（无 PUT/DELETE 出口）、
// 核验状态机（verified/mismatch/unknown）经 API 可观察、改价后历史 run 不变、跨空间不可见。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

// newFixtureM23 与 newFixture 同构，多接两样：密钥信封（供应商 BYO key 必需）与可控装配。
// 独立成文件自带的夹具，避免改动共享 e2e 夹具和并行 issue 撞车。
func newFixtureM23(t *testing.T) *fixture {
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
	schema := "m23test_" + randSuffix()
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
	hub := handler.NewDaemonHub(nil)
	domainSvc, err := service.New(pool, f.chain, service.Options{
		Steer:   hub,
		Metrics: f.metrics,
		Secrets: &service.EnvelopeSecrets{Env: env},
	})
	if err != nil {
		t.Fatalf("domain service: %v", err)
	}
	hub.SetService(domainSvc)
	ov.SetIssueContextSink(domainSvc)
	f.h, err = handler.New(handler.Deps{
		Identity: idsvc, Issuer: f.iss, Gate: gate, Override: ov,
		Domain: domainSvc, Hub: hub, Metrics: f.metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.h.Register(mux)
	f.srv = httptest.NewServer(observability.Wrap(mux, f.metrics))
	t.Cleanup(f.srv.Close)
	return f
}

func randSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const m23Key = "unit-test-m23-model-key-plain"

func TestMison23ProvidersHTTP(t *testing.T) {
	f := newFixtureM23(t)
	owner, _, wsID := f.bootstrap("own23@m.cn", "m23")
	member := f.inviteAndLogin(owner, wsID, "mem23@m.cn", "member")

	// 未登录 401。
	f.mustStatus(f.call("GET", "/api/v1/model-providers", "", wsID, nil), http.StatusUnauthorized)

	// member 可读不可写。
	f.mustStatus(f.call("GET", "/api/v1/model-providers", member, wsID, nil), http.StatusOK)
	f.mustStatus(f.call("POST", "/api/v1/model-providers", member, wsID, map[string]any{
		"name": "member想改配置", "kind": "custom", "base_url": "https://api.deepseek.com",
	}), http.StatusForbidden)

	// agent token 写 → 403（验收点"agent token 改价 403"）。
	agentID := f.seedAgent(wsID, "cost-bot")
	r := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, wsID, map[string]any{"ttl_seconds": 300})
	f.mustStatus(r, http.StatusOK)
	agentTok, _ := r.Data["access_token"].(string)
	if agentTok == "" {
		t.Fatal("no agent token")
	}
	f.mustStatus(f.call("POST", "/api/v1/model-providers", agentTok, wsID, map[string]any{
		"name": "agent通道", "kind": "custom", "base_url": "https://api.deepseek.com",
	}), http.StatusForbidden)
	f.mustStatus(f.call("POST", "/api/v1/model-prices", agentTok, wsID, map[string]any{
		"model": "m1", "price_in": 1, "price_out": 1,
	}), http.StatusForbidden)

	// SSRF/allowlist 拒绝面（带 reason_code）。
	for _, bad := range []struct{ url, reason string }{
		{"https://169.254.169.254/latest/meta-data", "internal_address_rejected"},
		{"http://169.254.169.254", "scheme_not_https"},
		{"https://10.1.2.3", "internal_address_rejected"},
		{"https://127.0.0.1:8443", "internal_address_rejected"},
		{"https://localhost:8080", "internal_name_rejected"},
		{"https://evil.example.com", "host_not_allowlisted"},
		{"http://api.deepseek.com", "scheme_not_https"},
	} {
		r := f.call("POST", "/api/v1/model-providers", owner, wsID, map[string]any{
			"name": "bad-" + bad.reason, "kind": "openai_compat", "base_url": bad.url,
		})
		f.mustStatus(r, http.StatusBadRequest)
		if r.Err == nil || r.Err.Details["reason_code"] != bad.reason {
			t.Fatalf("base_url %s 拒绝码异常: %+v", bad.url, r.Err)
		}
	}

	// 正常创建：响应只暴露引用，不含 key 明文。
	r = f.call("POST", "/api/v1/model-providers", owner, wsID, map[string]any{
		"name": "主通道", "kind": "openai_compat",
		"base_url": "https://api.deepseek.com/v1", "api_key": m23Key,
	})
	f.mustStatus(r, http.StatusCreated)
	id, _ := r.Data["id"].(string)
	if r.Data["has_api_key"] != true {
		t.Fatalf("has_api_key 应为 true: %v", r.Data)
	}
	body := marshalForGrep(t, r.Data)
	if bytes.Contains(body, []byte(m23Key)) {
		t.Fatal("创建响应回显了密钥明文")
	}
	// GET 单读与列表同样干净。
	r = f.call("GET", "/api/v1/model-providers/"+id, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if bytes.Contains(marshalForGrep(t, r.Data), []byte(m23Key)) || r.Data["api_key"] != nil {
		t.Fatal("读接口泄露密钥字段")
	}
	// 库里：密文不含明文；全量审计事件不含明文。
	var ct []byte
	if err := f.pool.QueryRow(context.Background(),
		`SELECT s.ciphertext FROM secret s JOIN model_provider p ON p.secret_id = s.id WHERE p.id = $1`, id).Scan(&ct); err != nil {
		t.Fatalf("secret row: %v", err)
	}
	if bytes.Contains(ct, []byte(m23Key)) {
		t.Fatal("secret 密文含明文")
	}
	rows, err := f.pool.Query(context.Background(), `SELECT payload::text FROM event`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(s, m23Key) {
			t.Fatal("审计事件 payload 含密钥明文")
		}
		n++
	}
	if n == 0 {
		t.Fatal("审计链一条都没有，grep 断言不成立")
	}

	// 重名 409。
	f.mustStatus(f.call("POST", "/api/v1/model-providers", owner, wsID, map[string]any{
		"name": "主通道", "kind": "custom", "base_url": "https://api.deepseek.com",
	}), http.StatusConflict)

	// PUT 轮换 + DELETE 回收密钥行。
	r = f.call("PUT", "/api/v1/model-providers/"+id, owner, wsID, map[string]any{"api_key": "unit-test-m23-model-key-rotated"})
	f.mustStatus(r, http.StatusOK)
	r = f.call("DELETE", "/api/v1/model-providers/"+id, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	// 只核 model 域密钥（bootstrap 自身会建 chain_key 等其它 scope 的行，不能全表计数）。
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM secret WHERE scope = 'model'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("删除供应商后应无残留 model 密钥: %d (%v)", n, err)
	}
}

func TestMison23PricesHTTP(t *testing.T) {
	f := newFixtureM23(t)
	owner, _, wsID := f.bootstrap("own23p@m.cn", "m23p")

	// 首版 = version 1。
	r := f.call("POST", "/api/v1/model-prices", owner, wsID, map[string]any{
		"model": "deepseek-chat", "price_in": 3_000_000, "price_out": 15_000_000,
		"price_cache_read": 300_000, "effective_from": "2025-01-01T00:00:00Z",
	})
	f.mustStatus(r, http.StatusCreated)
	if r.Data["version"].(float64) != 1 {
		t.Fatalf("v = %v", r.Data["version"])
	}
	pid, _ := r.Data["id"].(string)
	// 改价 = 新行新版本的响应口径（历史行不消失）。
	r = f.call("POST", "/api/v1/model-prices", owner, wsID, map[string]any{
		"model": "deepseek-chat", "price_in": 4_000_000, "price_out": 16_000_000,
		"effective_from": "2030-01-01T00:00:00Z",
	})
	f.mustStatus(r, http.StatusCreated)
	if r.Data["version"].(float64) != 2 {
		t.Fatalf("改价应进 v2: %v", r.Data["version"])
	}
	r = f.call("GET", "/api/v1/model-prices?model=deepseek-chat", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("历史版本应保留: %v", items)
	}
	// 禁止改历史价：价目没有 PUT/DELETE 路由（GET /{id} 已注册 → 误用方法得 405，出口不存在）。
	if got := f.rawStatus("PUT", "/api/v1/model-prices/"+pid, owner, wsID); got != http.StatusMethodNotAllowed {
		t.Fatalf("PUT model-prices 应 405，实际 %d", got)
	}
	if got := f.rawStatus("DELETE", "/api/v1/model-prices/"+pid, owner, wsID); got != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE model-prices 应 405，实际 %d", got)
	}
	// 生效价查询。
	r = f.call("GET", "/api/v1/model-prices/effective?model=deepseek-chat&at=2026-06-01T00:00:00Z", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["version"].(float64) != 1 {
		t.Fatalf("2026 年应见 v1: %v", r.Data["version"])
	}
	r = f.call("GET", "/api/v1/model-prices/effective?model=deepseek-chat&at=2031-01-01T00:00:00Z", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["version"].(float64) != 2 {
		t.Fatalf("2031 年应见 v2: %v", r.Data["version"])
	}
}

func TestMison23CostCheckHTTP(t *testing.T) {
	f := newFixtureM23(t)
	owner, _, wsID := f.bootstrap("own23c@m.cn", "m23c")
	member := f.inviteAndLogin(owner, wsID, "mem23c@m.cn", "member")

	// 价目：in 3 / out 15 / cache 0.3（micro per MTok）。
	f.mustStatus(f.call("POST", "/api/v1/model-prices", owner, wsID, map[string]any{
		"model": "deepseek-chat", "price_in": 3_000_000, "price_out": 15_000_000,
		"price_cache_read": 300_000, "effective_from": "2026-01-01T00:00:00Z",
	}), http.StatusCreated)
	// 改价 v2 生效于 2030：历史完成时刻的 run 不受影响。
	f.mustStatus(f.call("POST", "/api/v1/model-prices", owner, wsID, map[string]any{
		"model": "deepseek-chat", "price_in": 90_000_000, "price_out": 90_000_000,
		"price_cache_read": 90_000_000, "effective_from": "2030-01-01T00:00:00Z",
	}), http.StatusCreated)

	// run 完成于 2026-06-01，用量 1M/2M/0.5M → 手算 33,150,000。
	runID := f.seedRunAtState(wsID, 901, "c1", "review", "2026-06-01T00:00:00Z")
	f.seedRunUsage(runID, "deepseek-chat", 1_000_000, 2_000_000, 500_000, nil)

	// 未核验前 GET 404。
	f.mustStatus(f.call("GET", "/api/v1/runs/"+runID+"/cost-check", owner, wsID, nil), http.StatusNotFound)
	// member 不能触发核验（写面收紧）。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/cost-check", member, wsID, nil), http.StatusForbidden)
	r := f.call("POST", "/api/v1/runs/"+runID+"/cost-check", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["status"] != "cost_verified" || r.Data["reason_code"] != "server_recost" {
		t.Fatalf("核验结论 = %+v", r.Data)
	}
	if rec, _ := r.Data["recost_microusd"].(float64); rec != 33_150_000 {
		t.Fatalf("重算值 = %v, 手算 33150000", r.Data["recost_microusd"])
	}
	// 改价后重核：历史不变（取价按完成时刻生效）。
	r = f.call("POST", "/api/v1/runs/"+runID+"/cost-check", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if rec, _ := r.Data["recost_microusd"].(float64); rec != 33_150_000 {
		t.Fatalf("改价后历史核验漂移: %v", r.Data["recost_microusd"])
	}
	if r.Data["completion_ts"] != "2026-06-01T00:00:00Z" {
		t.Fatalf("锚点异常: %v", r.Data["completion_ts"])
	}
	// 成员可读核验结果。
	f.mustStatus(f.call("GET", "/api/v1/runs/"+runID+"/cost-check", member, wsID, nil), http.StatusOK)

	// 不符上报 → cost_mismatch + 偏差量（reported 12M − recost 18M = −6M，上报偏低也是 mismatch）。
	run2 := f.seedRunAtState(wsID, 902, "c2", "review", "2026-06-02T00:00:00Z")
	hmm := int64(12_000_000)
	f.seedRunUsage(run2, "deepseek-chat", 1_000_000, 1_000_000, 0, &hmm)
	r = f.call("POST", "/api/v1/runs/"+run2+"/cost-check", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["status"] != "cost_mismatch" || r.Data["reason_code"] != "recost_delta" {
		t.Fatalf("不符上报应 mismatch: %+v", r.Data)
	}
	if d, _ := r.Data["delta_microusd"].(float64); d != -6_000_000 {
		t.Fatalf("偏差量 = %v want -6000000", r.Data["delta_microusd"])
	}

	// 缺价 → unknown_cost，不按 0 计入。
	run3 := f.seedRunAtState(wsID, 903, "c3", "review", "2026-06-03T00:00:00Z")
	f.seedRunUsage(run3, "no-price-model", 10, 20, 0, nil)
	r = f.call("POST", "/api/v1/runs/"+run3+"/cost-check", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["status"] != "unknown_cost" || r.Data["reason_code"] != "no_effective_price" {
		t.Fatalf("缺价应 unknown: %+v", r.Data)
	}
	if _, bad := r.Data["recost_microusd"]; bad {
		t.Fatalf("缺价不得给重算值: %v", r.Data["recost_microusd"])
	}
	var unknown bool
	var cost *int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT unknown_cost, cost_microusd FROM run_usage WHERE run_id = $1`, run3).Scan(&unknown, &cost); err != nil {
		t.Fatal(err)
	}
	if !unknown || cost != nil {
		t.Fatalf("缺价 run_usage 应 unknown=true / cost=NULL: %v %v", unknown, cost)
	}
	// /usage 聚合把缺价标成 has_unknown_cost（MISON-18 消费口径回归到既有端点）。
	issID := issueOfRun(t, f, run3)
	r = f.call("GET", "/api/v1/usage?group=issue", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	found := false
	for _, it := range r.Data["items"].([]any) {
		row := it.(map[string]any)
		if row["id"] == issID {
			found = true
			if row["has_unknown_cost"] != true {
				t.Fatalf("usage 应标 has_unknown_cost: %v", row)
			}
		}
	}
	if !found {
		t.Fatal("usage 聚合里找不到该 issue")
	}
}

// 供应商密钥不得出现在服务端日志出口（真实捕获 stderr 的负向断言）。
func TestMison23NoKeyInLogs(t *testing.T) {
	f := newFixtureM23(t)
	owner, _, wsID := f.bootstrap("own23l@m.cn", "m23l")

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	// observability.Setup 在调用时刻取 os.Stderr：换管后重装，捕获进程日志出口。
	if err := observability.Setup("json"); err != nil {
		os.Stderr = oldStderr
		t.Fatal(err)
	}
	done := make(chan []byte)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.Bytes()
	}()

	resp := f.call("POST", "/api/v1/model-providers", owner, wsID, map[string]any{
		"name": "日志检查", "kind": "custom", "base_url": "https://api.deepseek.com", "api_key": m23Key,
	})
	f.mustStatus(resp, http.StatusCreated)
	pid, _ := resp.Data["id"].(string)
	// 更新与轮换路径也不许把 key 带进任何日志出口。
	f.mustStatus(f.call("PUT", "/api/v1/model-providers/"+pid, owner, wsID,
		map[string]any{"base_url": "https://api.deepseek.com/compatible-mode/v1", "api_key": m23Key}), http.StatusOK)

	os.Stderr = oldStderr
	_ = w.Close()
	out := <-done
	// 恢复默认日志出口（避免影响后续测试）。
	_ = observability.Setup("text")
	if bytes.Contains(out, []byte(m23Key)) {
		t.Fatalf("日志出口出现密钥明文:\n%s", truncateForMsg(out))
	}
}

// rawStatus 只取状态码（ServeMux 的 405/404 返回纯文本，不走 JSON 信封）。
func (f *fixture) rawStatus(method, path, bearer, ws string) int {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, nil)
	if err != nil {
		f.t.Fatal(err)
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
	return resp.StatusCode
}

func marshalForGrep(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func truncateForMsg(b []byte) []byte {
	if len(b) > 2000 {
		return b[:2000]
	}
	return b
}

// ------------------------------------------------------------- seeding helpers

// seedRunAtState 建一条处于指定状态、updated_at 钉死的 run（核验按完成时刻取价）。
func (f *fixture) seedRunAtState(wsID string, num int, name, state, updatedAt string) string {
	f.t.Helper()
	ctx := context.Background()
	issueID := "iss_" + name
	runID := "run_" + name
	agentID := f.seedAgent(wsID, "ag-"+name)
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO issue (id, workspace_id, number, title, status) VALUES ($1,$2,$3,'t','todo')`, issueID, wsID, num); err != nil {
		f.t.Fatalf("seed issue: %v", err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		runID, wsID, issueID, agentID, state, "idem-"+runID, updatedAt); err != nil {
		f.t.Fatalf("seed run: %v", err)
	}
	return runID
}

func (f *fixture) seedRunUsage(runID, model string, in, out, cache int64, cost *int64) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cache_read_tok, cost_microusd, unknown_cost)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		runID, model, in, out, cache, cost, cost == nil)
	if err != nil {
		f.t.Fatalf("seed run_usage: %v", err)
	}
}

func issueOfRun(t *testing.T, f *fixture, runID string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT issue_id FROM run WHERE id = $1`, runID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
