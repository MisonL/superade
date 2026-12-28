package store_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

// const wantTables 是迁移全量后的建表总数（0001 建 45 + 0002 的 auth_session；
// 0007 补 budget/budget_alert；0009 再补 run_cost_check = 49；0006/0008 只加列/约束
// 不建表；0016 补 feishu_outbound 出站队列 = 50；0017 补 gate_review_request 第二路
// 评审请求 = 51；0018 补 gate_pr_delivery 留痕投递 = 52；0019 补 pr_sync_job PR 状态
// 回流队列 = 53）。加表是刻意动作：改这里的数字要
// 与对应迁移同 PR，评审时对照。
// 新增迁移时同步更新，与 SPEC-P1-04 的 DDL 清单对账。
const wantTables = 53

// TestMigrationRoundTripPostgres 在真实 PostgreSQL 上验证 up -> down -> up 往返，
// 并顺带验证 sqlc 生成代码对 jsonb/bytea/timestamptz 的映射。
// 需要 SUPERADE_TEST_DATABASE_URL（CI 用 postgres:17 service；本地可用 docker）。
func TestMigrationRoundTripPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERADE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERADE_TEST_DATABASE_URL not set; skipping PostgreSQL round-trip (CI runs it on postgres:17)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}

	// 独立 schema，避免污染目标库；down 后 schema 内应为空，算是一次"干净库"验证。
	schema := fmt.Sprintf("migtest_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		if _, err := admin.Exec(dropCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Logf("drop schema %s: %v", schema, err)
		}
		_ = admin.Close(dropCtx)
	})

	if err := store.Health(ctx, pool); err != nil {
		t.Fatalf("health: %v", err)
	}

	// up -> wantTables 张表
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if got := tableCount(t, ctx, pool, schema); got != wantTables {
		t.Fatalf("after up: got %d tables, want %d", got, wantTables)
	}
	exerciseQueries(t, ctx, pool)

	// down -> 空 schema
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", false); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if got := tableCount(t, ctx, pool, schema); got != 0 {
		t.Fatalf("after down: got %d tables, want 0 (down 未删干净)", got)
	}

	// 再次 up -> wantTables 张表（验证 down 后可以重新建起）
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	if got := tableCount(t, ctx, pool, schema); got != wantTables {
		t.Fatalf("after second up: got %d tables, want %d", got, wantTables)
	}
}

func tableCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = $1 AND table_type = 'BASE TABLE'`,
		schema,
	).Scan(&n)
	if err != nil {
		t.Fatalf("count tables in %s: %v", schema, err)
	}
	return n
}

// exerciseQueries 用 sqlc 生成代码做一轮最小写读，覆盖 workspace/issue/run/event
// 四类表与 jsonb/bytea/timestamptz 映射；失败即说明生成代码与 DDL 不一致。
func exerciseQueries(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	q := sqlc.New(pool)

	ws, err := q.CreateWorkspace(ctx, sqlc.CreateWorkspaceParams{
		ID: "ws_migtest", Slug: "migtest", DisplayName: "Migration Test", Settings: []byte("{}"),
	})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	if _, err := q.GetWorkspace(ctx, ws.ID); err != nil {
		t.Fatalf("get workspace: %v", err)
	}

	issue, err := q.CreateIssue(ctx, sqlc.CreateIssueParams{
		ID: "iss_migtest", WorkspaceID: ws.ID, Number: 1, Title: "round trip", Status: "todo",
		CiMode: "ci", Source: "manual",
	})
	if err != nil {
		t.Fatalf("create issue: %v", err)
	}
	if _, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: ws.ID, ID: issue.ID}); err != nil {
		t.Fatalf("get issue: %v", err)
	}

	if _, err := q.UpsertChainHead(ctx, sqlc.UpsertChainHeadParams{
		WorkspaceID: ws.ID, LastSeq: 1, LastHash: make([]byte, 32),
	}); err != nil {
		t.Fatalf("upsert chain head: %v", err)
	}
	if _, err := q.AppendAuditEvent(ctx, sqlc.AppendAuditEventParams{
		WorkspaceID: ws.ID, Seq: 1, Ts: time.Now().UTC(), ActorType: "system", ActorID: "migtest",
		Verb: "create", ObjectType: "workspace", ObjectID: ws.ID,
		Payload: []byte(`{"k":"v"}`), PrevHash: make([]byte, 32), Hash: make([]byte, 32),
	}); err != nil {
		t.Fatalf("append audit event: %v", err)
	}
	events, err := q.ListAuditEvents(ctx, sqlc.ListAuditEventsParams{WorkspaceID: ws.ID, Seq: 0, Limit: 10})
	if err != nil {
		t.Fatalf("list audit events: %v", err)
	}
	if len(events) != 1 || string(events[0].Payload) != `{"k": "v"}` {
		t.Fatalf("unexpected audit events: %+v", events)
	}
}
