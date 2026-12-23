package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

// REST 契约测试：需要真实 PostgreSQL 17（CI services 提供；本地 docker 起一个）。

const chainKey = "handler-test-chain-key-01234567"

type apiHarness struct {
	t    *testing.T
	srv  http.Handler
	pool *pgxpool.Pool
	ws   string
	q    *sqlc.Queries
}

func newAPI(t *testing.T) *apiHarness {
	t.Helper()
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; 跳过 REST 集成测试")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("apitest_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Exec(c, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		_ = admin.Close(c)
	})

	spine, err := audit.NewSpine([]byte(chainKey))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(pool, spine, service.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHarness{t: t, pool: pool, q: sqlc.New(pool), srv: New(svc, HeaderResolver{}).Routes()}

	// 建空间（走 REST，必须是 user 身份），后续请求都带上它的作用域
	st, body := h.do(http.MethodPost, "/api/v1/workspaces", "user", "user-1", "", map[string]any{
		"slug": "rest-main", "display_name": "REST 主空间",
	})
	if st != 201 {
		t.Fatalf("create workspace = %d %s", st, body)
	}
	var ws struct {
		ID string `json:"id"`
	}
	mustDecode(t, body, &ws)
	if ws.ID == "" {
		t.Fatal("empty workspace id")
	}
	h.ws = ws.ID

	// 夹具：runtime + agent（配置 CRUD 属后续 issue，这里直接落库）
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-1", WorkspaceID: h.ws, Name: "rt-1", Status: "online"}); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if _, err := h.q.CreateAgent(ctx, sqlc.CreateAgentParams{
		ID: "agent-1", WorkspaceID: h.ws, Name: "Ada", Instructions: "", Visibility: "workspace"}); err != nil {
		t.Fatalf("agent: %v", err)
	}
	return h
}

// do 发一次请求；actor/workspace 为空表示不带身份头。
func (h *apiHarness) do(method, path, actorType, actorID, ws string, body any) (int, []byte) {
	h.t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	if actorType != "" {
		req.Header.Set(headerActorType, actorType)
		req.Header.Set(headerActorID, actorID)
		req.Header.Set(headerWorkspace, ws)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (h *apiHarness) user() (string, string)  { return string(domain.ActorUser), "user-1" }
func (h *apiHarness) agent() (string, string) { return string(domain.ActorAgent), "agent-1" }

func mustDecode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

type errResp struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func (h *apiHarness) expectErr(method, path, actorType, actorID string, body any, status int, code string) errResp {
	h.t.Helper()
	return h.expectErrWS(method, path, actorType, actorID, h.ws, body, status, code)
}

// expectErrWS 允许显式指定作用域（测跨租户时不能用 h.ws）。
func (h *apiHarness) expectErrWS(method, path, actorType, actorID, ws string, body any, status int, code string) errResp {
	h.t.Helper()
	got, b := h.do(method, path, actorType, actorID, ws, body)
	var e errResp
	mustDecode(h.t, b, &e)
	if got != status || e.Error.Code != code {
		h.t.Fatalf("%s %s = %d/%s, want %d/%s (body %s)", method, path, got, e.Error.Code, status, code, b)
	}
	return e
}

// TestRESTRequiresIdentity 覆盖 fail-closed：没有身份头一律 401。
func TestRESTRequiresIdentity(t *testing.T) {
	h := newAPI(t)
	h.expectErr(http.MethodGet, "/api/v1/issues", "", "", nil, 401, "missing_identity")
	// resolver 未配置时也应 401（不假装已鉴权）
	nilSrv := New(nil, nil).Routes()
	rec := httptest.NewRecorder()
	nilSrv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/issues", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-resolver status = %d", rec.Code)
	}
}

// TestRESTHappyPath 覆盖 issue/run 端到端：建项目→建需求→评论触发→认领→运行→带证据进评审→人合并。
func TestRESTHappyPath(t *testing.T) {
	h := newAPI(t)
	at, id := h.user()

	st, b := h.do(http.MethodPost, "/api/v1/projects", at, id, h.ws, map[string]any{"name": "对账服务"})
	if st != 201 {
		t.Fatalf("create project = %d %s", st, b)
	}
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	mustDecode(t, b, &proj)
	if proj.Slug == "" {
		t.Fatal("slug should be derived from name")
	}

	st, b = h.do(http.MethodPost, "/api/v1/issues", at, id, h.ws, map[string]any{
		"project_id": proj.ID, "title": "导出对账单", "acceptance": "CSV 金额对平", "ci_mode": "none",
	})
	if st != 201 {
		t.Fatalf("create issue = %d %s", st, b)
	}
	var iss struct {
		ID     string `json:"id"`
		Number int64  `json:"number"`
		CIMode string `json:"ci_mode"`
		Status string `json:"status"`
	}
	mustDecode(t, b, &iss)
	if iss.Number != 1 || iss.CIMode != "none" || iss.Status != "todo" {
		t.Fatalf("issue = %+v", iss)
	}

	// 评论带 assign 意图 → 服务端起 run 并落 trigger_outcome
	st, b = h.do(http.MethodPost, "/api/v1/issues/"+iss.ID+"/comments", at, id, h.ws, map[string]any{
		"content": "@Ada 来", "intent": "assign", "mentions": []any{map[string]any{"kind": "agent", "id": "agent-1"}},
	})
	if st != 201 {
		t.Fatalf("create comment = %d %s", st, b)
	}
	var cres struct {
		Comment struct {
			ID string `json:"id"`
		} `json:"comment"`
		Runs []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"runs"`
		Outcomes []struct {
			Outcome string `json:"outcome"`
			Intent  string `json:"intent"`
		} `json:"trigger_outcomes"`
	}
	mustDecode(t, b, &cres)
	if len(cres.Runs) != 1 || cres.Runs[0].State != "queued" {
		t.Fatalf("runs = %+v", cres.Runs)
	}
	if len(cres.Outcomes) != 1 || cres.Outcomes[0].Outcome != "queued" || cres.Outcomes[0].Intent != "assign" {
		t.Fatalf("outcomes = %+v", cres.Outcomes)
	}
	runID := cres.Runs[0].ID

	// 触发评论可反查 trigger_outcome
	st, b = h.do(http.MethodGet, "/api/v1/comments/"+cres.Comment.ID+"/trigger-outcomes", at, id, h.ws, nil)
	if st != 200 {
		t.Fatalf("list outcomes = %d %s", st, b)
	}

	// agent 认领 → 拿到 lease_epoch
	atA, idA := h.agent()
	st, b = h.do(http.MethodPost, "/api/v1/runs/"+runID+"/claim", atA, idA, h.ws, map[string]any{"runtime_id": "rt-1"})
	if st != 200 {
		t.Fatalf("claim = %d %s", st, b)
	}
	var claimed struct {
		State      string `json:"state"`
		LeaseEpoch int64  `json:"lease_epoch"`
	}
	mustDecode(t, b, &claimed)
	if claimed.State != "claimed" || claimed.LeaseEpoch != 1 {
		t.Fatalf("claimed = %+v", claimed)
	}

	// 逐步推进（占用态必须带 epoch）
	step := func(to string, extra map[string]any) (int, []byte) {
		body := map[string]any{"to": to, "lease_epoch": claimed.LeaseEpoch}
		for k, v := range extra {
			body[k] = v
		}
		return h.do(http.MethodPost, "/api/v1/runs/"+runID+"/transitions", atA, idA, h.ws, body)
	}
	if st, b := step("preparing", nil); st != 200 {
		t.Fatalf("preparing = %d %s", st, b)
	}
	if st, b := step("working", nil); st != 200 {
		t.Fatalf("working = %d %s", st, b)
	}
	// 跳步：working 之后想直接 merged 一律 409
	h.expectErr(http.MethodPost, "/api/v1/runs/"+runID+"/transitions", atA, idA, map[string]any{
		"to": "merged", "lease_epoch": claimed.LeaseEpoch,
	}, 409, "illegal_transition")
	// 旧 epoch 被 fencing 拒
	h.expectErr(http.MethodPost, "/api/v1/runs/"+runID+"/transitions", atA, idA, map[string]any{
		"to": "interrupted", "lease_epoch": 99,
	}, 409, "fenced")

	// 带证据进评审（ci_mode=none：隔离执行通过即降级放行）
	st, b = step("review", map[string]any{"evidence": map[string]any{
		"head_sha": "sha-1", "test_cmd": "go test ./...", "test_exit": 0,
		"has_test": true, "log_hash": "sha256:1", "summary": "ok",
	}})
	if st != 200 {
		t.Fatalf("review = %d %s", st, b)
	}
	var inReview struct {
		State              string `json:"state"`
		EvidenceVerifiedBy string `json:"evidence_verified_by"`
		AllowedNext        []string
	}
	mustDecode(t, b, &inReview)
	if inReview.State != "review" || inReview.EvidenceVerifiedBy != "daemon" {
		t.Fatalf("inReview = %+v", inReview)
	}

	// agent 批准合并 → 403（授权门先拦下 review 这类终态动作；状态机里的
	// actor_not_allowed 守卫由 service 层用例单独证明，见 TestReviewDoneMergeRequiresUser）
	h.expectErr(http.MethodPost, "/api/v1/runs/"+runID+"/review", atA, idA,
		map[string]any{"decision": "approve"}, 403, "permission_denied")
	// 人批准 → merged
	st, b = h.do(http.MethodPost, "/api/v1/runs/"+runID+"/review", at, id, h.ws,
		map[string]any{"decision": "approve", "expected_head_sha": "sha-1"})
	if st != 200 {
		t.Fatalf("approve = %d %s", st, b)
	}
	var merged struct {
		State   string  `json:"state"`
		EndedAt *string `json:"ended_at"`
	}
	mustDecode(t, b, &merged)
	if merged.State != "merged" || merged.EndedAt == nil {
		t.Fatalf("merged = %+v", merged)
	}
	// 终态后任何迁移都 409
	h.expectErr(http.MethodPost, "/api/v1/runs/"+runID+"/transitions", at, id, map[string]any{
		"to": "queued",
	}, 409, "illegal_transition")

	// 审计链可按 workspace 读回并校验
	events := readChain(t, h.pool, h.ws)
	if len(events) < 8 {
		t.Fatalf("too few audit events: %d", len(events))
	}
}

// TestRESTErrorContract 覆盖 SPEC-P1-03 §0 的错误形状与状态码语义。
func TestRESTErrorContract(t *testing.T) {
	h := newAPI(t)
	at, id := h.user()

	e := h.expectErr(http.MethodGet, "/api/v1/issues/does-not-exist", at, id, nil, 404, "not_found")
	if e.Error.Message == "" {
		t.Fatal("error message should not be empty")
	}
	// 未知字段被拒（而不是静默忽略）
	h.expectErr(http.MethodPost, "/api/v1/issues", at, id, map[string]any{
		"title": "x", "sudo": true,
	}, 400, "invalid_json")
	// 空标题
	h.expectErr(http.MethodPost, "/api/v1/issues", at, id, map[string]any{"title": "  "}, 400, "title_required")
	// 未知状态
	st, b := h.do(http.MethodPost, "/api/v1/issues", at, id, h.ws, map[string]any{"title": "ok", "status": "nope"})
	if st != 400 {
		t.Fatalf("unknown status = %d %s", st, b)
	}
	// 跨 workspace 读别人的资源 → 404
	h.expectErrWS(http.MethodGet, "/api/v1/workspaces", string(domain.ActorUser), "user-1", "ws_other", nil, 404, "not_found")
	// 非法 actor 类型
	h.expectErr(http.MethodGet, "/api/v1/issues", "ghost", "x", nil, 401, "bad_actor_type")
}

// TestRESTIdempotencyKeyHeader 覆盖 Idempotency-Key 头去重：首建 201、重放 200 且同一个 run。
func TestRESTIdempotencyKeyHeader(t *testing.T) {
	h := newAPI(t)
	at, id := h.user()
	_, b := h.do(http.MethodPost, "/api/v1/issues", at, id, h.ws, map[string]any{"title": "幂等用例"})
	var iss struct {
		ID string `json:"id"`
	}
	mustDecode(t, b, &iss)

	body := map[string]any{"issue_id": iss.ID, "agent_id": "agent-1"}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", jsonBody(t, body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerActorType, at)
	req.Header.Set(headerActorID, id)
	req.Header.Set(headerWorkspace, h.ws)
	req.Header.Set("Idempotency-Key", "ik-1")
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("first = %d %s", rec.Code, rec.Body)
	}
	var first struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	mustDecode(t, rec.Body.Bytes(), &first)

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/runs", jsonBody(t, body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set(headerActorType, at)
	req2.Header.Set(headerActorID, id)
	req2.Header.Set(headerWorkspace, h.ws)
	req2.Header.Set("Idempotency-Key", "ik-1")
	rec2 := httptest.NewRecorder()
	h.srv.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("replay = %d %s", rec2.Code, rec2.Body)
	}
	var second struct {
		ID string `json:"id"`
	}
	mustDecode(t, rec2.Body.Bytes(), &second)
	if second.ID != first.ID {
		t.Fatalf("replay created a new run: %s vs %s", second.ID, first.ID)
	}
}

// TestRESTCancelAndRecover 覆盖取消幂等与租约过期回收端点。
func TestRESTCancelAndRecover(t *testing.T) {
	h := newAPI(t)
	at, id := h.user()
	_, b := h.do(http.MethodPost, "/api/v1/issues", at, id, h.ws, map[string]any{"title": "取消用例"})
	var iss struct {
		ID string `json:"id"`
	}
	mustDecode(t, b, &iss)
	st, b := h.do(http.MethodPost, "/api/v1/runs", at, id, h.ws, map[string]any{
		"issue_id": iss.ID, "agent_id": "agent-1", "idempotency_key": "k1",
	})
	if st != 201 {
		t.Fatalf("enqueue = %d %s", st, b)
	}
	var run struct {
		ID string `json:"id"`
	}
	mustDecode(t, b, &run)

	for i := 0; i < 3; i++ {
		st, b = h.do(http.MethodPost, "/api/v1/runs/"+run.ID+"/cancel", at, id, h.ws, map[string]any{"reason": "不做了"})
		if st != 200 {
			t.Fatalf("cancel %d = %d %s", i, st, b)
		}
	}
	st, b = h.do(http.MethodPost, "/api/v1/runs/recover-expired", at, id, h.ws, map[string]any{})
	if st != 200 {
		t.Fatalf("recover = %d %s", st, b)
	}
	// agent 不能触发回收（属人/系统动作）
	h.expectErr(http.MethodPost, "/api/v1/runs/recover-expired", string(domain.ActorAgent), "agent-1", map[string]any{},
		403, "actor_not_allowed")
}

func jsonBody(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func readChain(t *testing.T, pool *pgxpool.Pool, ws string) []audit.StoredEvent {
	t.Helper()
	spine, err := audit.NewSpine([]byte(chainKey))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	events, err := spine.VerifyTx(ctx, tx, ws, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := spine.VerifyStored(make([]byte, audit.HashSize), 0, events); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	return events
}
