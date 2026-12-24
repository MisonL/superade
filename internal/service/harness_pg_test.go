package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

// 本文件是 PG 集成测试夹具：需要真实 PostgreSQL 17。
// 未设 SUPERADE_TEST_DATABASE_URL 时跳过（本地 docker postgres:17，CI 用 services 跑）。

const testChainKey = "unit-test-chain-key-0123456789ab" // 32 字节，仅测试用

type harness struct {
	t    *testing.T
	pool *pgxpool.Pool
	q    *sqlc.Queries
	svc  *Service
	ws   string
	// clock 可控，便于测租约过期回收。
	clock *fakeClock
	// 常用身份
	user    authz.Subject
	admin   authz.Subject
	agent1  authz.Subject
	agent2  authz.Subject
	unknown authz.Subject // 作用域外的 workspace
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time { return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.t = c.t.Add(d)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; 跳过 PostgreSQL 集成测试（CI 在 postgres:17 上跑）")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	schema := fmt.Sprintf("domtest_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		_, _ = admin.Exec(dropCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		_ = admin.Close(dropCtx)
	})

	h := &harness{
		t: t, pool: pool, q: sqlc.New(pool),
		clock: &fakeClock{t: time.Now().UTC().Truncate(time.Microsecond)},
		user:  authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-1", ExplicitRole: "owner"},
		admin: authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-admin", IsAdmin: true, IsOwner: true},
	}
	h.svc = h.service(nil)
	h.bootstrap()
	h.agent1 = authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-1", WorkspaceID: h.ws}
	h.agent2 = authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-2", WorkspaceID: h.ws}
	h.unknown = authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-1",
		WorkspaceID: "ws_not_exist", ExplicitRole: "owner"}
	return h
}

// service 复用同一连接池换一套依赖（可控时钟 / 自定义 verifier）。
func (h *harness) service(verifier EvidenceVerifier) *Service {
	svc, err := New(h.pool, h.appender(), Options{
		Verifier: verifier,
		LeaseTTL: 45 * time.Second,
		Now:      h.clock.Now,
	})
	if err != nil {
		h.t.Fatalf("service: %v", err)
	}
	return svc
}

// bootstrap 建 workspace（走 service，顺带验证链头首次创建）并铺夹具。
func (h *harness) bootstrap() {
	h.t.Helper()
	ctx := context.Background()
	ws, err := h.svc.CreateWorkspace(ctx, h.user, CreateWorkspaceInput{Slug: "dom-main", DisplayName: "主空间"})
	if err != nil {
		h.t.Fatalf("create workspace: %v", err)
	}
	h.ws = ws.ID
	h.user.WorkspaceID = ws.ID
	h.admin.WorkspaceID = ws.ID
	for _, u := range []struct{ id, email string }{
		{"user-1", "u1@example.invalid"},
		{"user-admin", "adm@example.invalid"},
	} {
		if _, err := h.q.CreateUser(ctx, sqlc.CreateUserParams{ID: u.id, Email: u.email, Name: u.id}); err != nil && !isUniqueViolation(err) {
			h.t.Fatalf("create user %s: %v", u.id, err)
		}
	}
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-1", WorkspaceID: h.ws, Name: "rt-1", Status: "online",
	}); err != nil && !isUniqueViolation(err) {
		h.t.Fatalf("create runtime: %v", err)
	}
	for _, a := range []struct{ id, name string }{{"agent-1", "Ada"}, {"agent-2", "Bo"}} {
		if _, err := h.q.CreateAgent(ctx, sqlc.CreateAgentParams{
			ID: a.id, WorkspaceID: h.ws, Name: a.name, RuntimeID: strPtr("rt-1"), Instructions: "", Visibility: "workspace",
		}); err != nil && !isUniqueViolation(err) {
			h.t.Fatalf("create agent %s: %v", a.id, err)
		}
	}
}

func (h *harness) project() sqlc.Project {
	h.t.Helper()
	p, err := h.svc.CreateProject(context.Background(), h.user, "结算服务", "", "workspace")
	if err != nil {
		h.t.Fatalf("create project: %v", err)
	}
	return p
}

// issueWith 建需求，ciMode 为空即默认 ci。
func (h *harness) issueWith(sub authz.Subject, projectID, ciMode string) sqlc.Issue {
	h.t.Helper()
	iss, err := h.svc.CreateIssue(context.Background(), sub, CreateIssueInput{
		ProjectID: projectID, Title: "支持按门店导出对账单", Acceptance: "导出 CSV 且金额对平", CIMode: ciMode,
	})
	if err != nil {
		h.t.Fatalf("create issue: %v", err)
	}
	return iss
}

func (h *harness) issue(sub authz.Subject, projectID string) sqlc.Issue {
	h.t.Helper()
	return h.issueWith(sub, projectID, "")
}

func (h *harness) enqueue(sub authz.Subject, issueID, agentID string) (sqlc.Run, bool) {
	h.t.Helper()
	res, err := h.svc.EnqueueRun(context.Background(), sub, EnqueueInput{
		IssueID: issueID, AgentID: agentID, IdempotencyKey: ids.New(),
	})
	if err != nil {
		h.t.Fatalf("enqueue: %v", err)
	}
	return res.Run, res.Replayed
}

// claim 认领并返回租约代次。
func (h *harness) claim(runID string) *int64 {
	h.t.Helper()
	res, err := h.svc.ClaimRun(context.Background(), h.agent1, runID, "rt-1", 0)
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}
	epoch := res.Lease.Epoch
	return &epoch
}

// toWorking 沿正路推到 working（占用态写都带上租约代次）。
func (h *harness) toWorking(runID string) *int64 {
	h.t.Helper()
	epoch := h.claim(runID)
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, runID,
		TransitionInput{To: domain.RunPreparing, LeaseEpoch: epoch}); err != nil {
		h.t.Fatalf("prepare: %v", err)
	}
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, runID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err != nil {
		h.t.Fatalf("start: %v", err)
	}
	return epoch
}

// resumeWorking 按 SPEC §3 把被证据门挡下的 run 重新跑起来：blocked -> queued -> claimed
// -> preparing -> working。证据被拒时 run 已落 blocked，重试必须走这条合法路径。
func (h *harness) resumeWorking(runID string) *int64 {
	h.t.Helper()
	if _, err := h.svc.TransitionRun(context.Background(), h.user, runID,
		TransitionInput{To: domain.RunQueued, Reason: "answer_given"}); err != nil {
		h.t.Fatalf("blocked -> queued: %v", err)
	}
	return h.toWorking(runID)
}

func goodEvidence() *EvidenceInput {
	return &EvidenceInput{
		HeadSHA: "sha-abc", TestCmd: "go test ./...", TestExit: 0,
		HasTest: true, LogHash: "sha256:log1", CIRef: "", Summary: "12 tests passed",
	}
}

// done 提交 run.done（带证据）。
func (h *harness) done(sub authz.Subject, runID string, epoch *int64, ev *EvidenceInput) (sqlc.Run, error) {
	h.t.Helper()
	return h.svc.TransitionRun(context.Background(), sub, runID, TransitionInput{
		To: domain.RunReview, LeaseEpoch: epoch, Evidence: ev,
	})
}

// events 读回整条链并校验（哈希 + prev_hash 衔接），失败即 fatal。
func (h *harness) appender() *audit.Appender {
	h.t.Helper()
	return &audit.Appender{Key: []byte(testChainKey)}
}

// events 读回该空间的审计链（顺带全量校验：链断了直接让测试失败）。
func (h *harness) events(ws string) []sqlc.Event {
	h.t.Helper()
	h.verifyChain(ws)
	return h.readEvents(ws)
}

func (h *harness) verifyChain(ws string) {
	h.t.Helper()
	n, err := h.appender().VerifyWorkspace(context.Background(), h.q, ws, 0, 0)
	if err != nil {
		h.t.Fatalf("chain verify failed (%d events checked): %v", n, err)
	}
}

// verifyChainErr 给负向用例用：篡改后校验必须返回错误（而不是让测试直接 fatal）。
func (h *harness) verifyChainErr(ws string) error {
	_, err := h.appender().VerifyWorkspace(context.Background(), h.q, ws, 0, 0)
	return err
}

func (h *harness) readEvents(ws string) []sqlc.Event {
	h.t.Helper()
	rows, err := h.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{
		WorkspaceID: ws, Seq: 0, Limit: 5000,
	})
	if err != nil {
		h.t.Fatalf("read events: %v", err)
	}
	return rows
}

// verbs 把链里的事件 verb 按顺序取出来，便于断言"每次写都留了痕"。
func verbs(events []sqlc.Event) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Verb)
	}
	return out
}

func mustSvcErr(t *testing.T, err error) *Error {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *service.Error, got %T: %v", err, err)
	}
	return se
}
