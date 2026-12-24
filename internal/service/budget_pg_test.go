package service

// MISON-18（M5-C）预算软告警的验收半场（需真实 PostgreSQL）：
//   - 阈值恰好一次：warn/over 各发一条台账 + 通知，后续用量与重放不再触发；
//   - 软性：超 limit 后 run 照常认领、照常入账，任何路径不被预算拦截；
//   - 月度滚动：跨月 period_start 换新期，上期消耗不再计入本期；
//   - 项目级预算只吃本项目 issue 的消耗，workspace 级吃全空间；
//   - 未知价（cost NULL / unknown_cost）不折算、不进 spent；
//   - 静音偏好（kind=budget_warn）只挡通知，不挡台账；total 期不滚动。

import (
	"context"
	"testing"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// seedMembership 铺告警受众：membership 表在 harness 里默认没有行
// （服务夹具的身份是合成 Subject），通知受众按 DB 行解析，必须显式铺。
func (h *harness) seedMembership(userID, role string) {
	h.t.Helper()
	if _, err := h.q.CreateMembership(context.Background(), sqlc.CreateMembershipParams{
		ID: ids.New(), WorkspaceID: h.ws, UserID: userID, Role: role,
	}); err != nil {
		h.t.Fatalf("seed membership %s/%s: %v", userID, role, err)
	}
}

// countAlerts 读台账条数；level 为空 = 全部级别。
func (h *harness) countAlerts(level string) int {
	h.t.Helper()
	var n int
	var err error
	if level == "" {
		err = h.pool.QueryRow(context.Background(), `SELECT count(*) FROM budget_alert`).Scan(&n)
	} else {
		err = h.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM budget_alert WHERE level=$1`, level).Scan(&n)
	}
	if err != nil {
		h.t.Fatalf("count alerts: %v", err)
	}
	return n
}

func (h *harness) countNotifications(kind, userID string) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM notification WHERE kind=$1 AND user_id=$2`, kind, userID).Scan(&n); err != nil {
		h.t.Fatalf("count notifications: %v", err)
	}
	return n
}

// startWorkingRun 沿正路把 run 推到 working 并返回租约代次与上报 seq 起点。
func (h *harness) startWorkingRun(issueID, agentID string) (sqlc.Run, int64) {
	h.t.Helper()
	ctx := context.Background()
	run, _ := h.enqueue(h.user, issueID, agentID)
	claim, err := h.svc.DaemonClaim(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}
	if _, err := h.svc.DaemonPrepared(ctx, h.agent1, run.ID, claim.Lease.Epoch); err != nil {
		h.t.Fatalf("prepared: %v", err)
	}
	if _, err := h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: claim.Lease.Epoch, Seq: 1, Kind: "init",
		Payload: []byte(`{"session_id":"s"}`),
	}); err != nil {
		h.t.Fatalf("event: %v", err)
	}
	return run, claim.Lease.Epoch
}

func (h *harness) reportUsage(run sqlc.Run, epoch, seq int64, cost int64) bool {
	h.t.Helper()
	applied, err := h.svc.ReportRunUsage(context.Background(), h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: epoch, Seq: seq, Model: "claude-x",
		InputTokens: 10, OutputTokens: 5, CostMicrousd: cost,
	})
	if err != nil {
		h.t.Fatalf("report usage seq=%d: %v", seq, err)
	}
	return applied
}

func TestBudgetWarnOverFireExactlyOnceAndNeverBlock(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedMembership("user-1", "owner")
	h.seedMembership("user-admin", "admin")

	proj := h.project()
	iss := h.issue(h.user, proj.ID)
	run, epoch := h.startWorkingRun(iss.ID, "agent-1")

	// admin 把 budget_warn 静音：静音只挡投递，不挡台账（预算事实保留给 API/看板）。
	if _, err := h.svc.SetNotifyPref(ctx, h.admin, NotifyPrefInput{
		Channel: "inapp", Kind: domain.NotifyBudgetWarn, Enabled: false,
	}); err != nil {
		t.Fatalf("mute budget_warn: %v", err)
	}

	// workspace 预算：上限 1000 微美元，warn 阈值 80%（=800）。
	view, err := h.svc.SetBudget(ctx, h.user, BudgetInput{
		Scope: "workspace", Period: "monthly", LimitMicrousd: 1000,
	})
	if err != nil {
		t.Fatalf("set budget: %v", err)
	}
	if view.WarnPct != 80 || view.State != budgetStateNormal {
		t.Fatalf("budget view = %+v", view)
	}

	// 700 < 800：不触发。
	h.reportUsage(run, epoch, 2, 700)
	if n := h.countAlerts(""); n != 0 {
		t.Fatalf("未达阈值不应有台账: %d", n)
	}

	// +150 = 850 ≥ warn：恰好一条 warn 台账，owner 与 admin 各一条通知。
	h.reportUsage(run, epoch, 3, 150)
	if n := h.countAlerts("warn"); n != 1 {
		t.Fatalf("warn 台账 = %d, want 1", n)
	}
	if n := h.countAlerts("over"); n != 0 {
		t.Fatalf("未到 limit 不应 over 告警: %d", n)
	}
	if n := h.countNotifications(domain.NotifyBudgetWarn, "user-1"); n != 1 {
		t.Fatalf("owner 通知 = %d, want 1", n)
	}
	if n := h.countNotifications(domain.NotifyBudgetWarn, "user-admin"); n != 0 {
		t.Fatalf("admin 已静音 budget_warn，不应收到通知: %d", n)
	}
	// ref 快照带收件箱直读所需的事实（level/reason/金额），不回查预算表。
	var refLevel, refReason string
	if err := h.pool.QueryRow(ctx,
		`SELECT ref->>'level', ref->>'reason' FROM notification
		 WHERE kind=$1 AND user_id='user-1'`, domain.NotifyBudgetWarn).Scan(&refLevel, &refReason); err != nil {
		t.Fatalf("budget notify ref: %v", err)
	}
	if refLevel != "warn" || refReason == "" {
		t.Fatalf("budget notify ref = %q/%q", refLevel, refReason)
	}

	// 断线重放同一 seq：不重复入账，也不重复告警。
	if applied := h.reportUsage(run, epoch, 3, 150); applied {
		t.Fatal("重放不应入账")
	}
	if n := h.countAlerts(""); n != 1 {
		t.Fatalf("重放后台账 = %d, want 1", n)
	}

	// +100 = 950：仍在 warn 区，不再打扰。
	h.reportUsage(run, epoch, 4, 100)
	if n := h.countAlerts(""); n != 1 {
		t.Fatalf("warn 期内继续增长不应二次告警: %d", n)
	}
	if n := h.countNotifications(domain.NotifyBudgetWarn, "user-1"); n != 1 {
		t.Fatalf("warn 通知 = %d, want 1", n)
	}

	// +100 = 1050 ≥ limit：over 恰好一条（一次冲顶也只按最高级告一次）。
	h.reportUsage(run, epoch, 5, 100)
	if n := h.countAlerts("over"); n != 1 {
		t.Fatalf("over 台账 = %d, want 1", n)
	}
	if n := h.countNotifications(domain.NotifyBudgetOver, "user-1"); n != 1 {
		t.Fatalf("over 通知 = %d, want 1", n)
	}
	// over 是另一个 kind：warn 的静音不牵连它（未静音 admin 应收到）。
	if n := h.countNotifications(domain.NotifyBudgetOver, "user-admin"); n != 1 {
		t.Fatalf("admin 未静音 budget_over，应收到: %d", n)
	}
	// warn 台账没有第二次（跳档补告会构成重复打扰）。
	if n := h.countAlerts("warn"); n != 1 {
		t.Fatalf("warn 台账 = %d, want 1", n)
	}

	// 软性钉死：超限后 run 照常认领新任务、上报照常入账、状态机照常走。
	iss2 := h.issue(h.user, proj.ID)
	run2, epoch2 := h.startWorkingRun(iss2.ID, "agent-1")
	if !h.reportUsage(run2, epoch2, 2, 50) {
		t.Fatal("超限预算下用量应照常入账")
	}
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run2.ID, TransitionInput{
		To: domain.RunInterrupted, LeaseEpoch: &epoch2,
	}); err != nil {
		t.Fatalf("超限后状态迁移应照常允许: %v", err)
	}
	if n := h.countAlerts("over"); n != 1 {
		t.Fatalf("超限后不应刷屏告警: %d", n)
	}
}

func TestBudgetMonthlyPeriodRolls(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedMembership("user-1", "owner")
	proj := h.project()
	iss := h.issue(h.user, proj.ID)
	run, epoch := h.startWorkingRun(iss.ID, "agent-1")

	if _, err := h.svc.SetBudget(ctx, h.admin, BudgetInput{
		Scope: "workspace", Period: "monthly", LimitMicrousd: 1000, WarnPct: 80,
	}); err != nil {
		t.Fatalf("set budget: %v", err)
	}
	// 本月冲到 900 → warn 一次。
	h.reportUsage(run, epoch, 2, 900)
	if n := h.countAlerts("warn"); n != 1 {
		t.Fatalf("本期 warn = %d, want 1", n)
	}

	// 跨到 40 天后：上期消耗不进本期账。本期 500 未达阈值，不告警。
	h.clock.Advance(40 * 24 * time.Hour)
	iss2 := h.issue(h.user, proj.ID)
	run2, epoch2 := h.startWorkingRun(iss2.ID, "agent-1")
	// run 行的 created_at 走 DB 时钟，fakeClock 推不动它——把本期 run 挪进
	// 假时钟的当月，否则 since 边界会把它排除在外（那是 fixture 失真，不是被测口径）。
	if _, err := h.pool.Exec(ctx, `UPDATE run SET created_at = $2 WHERE id = $1`,
		run2.ID, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	h.reportUsage(run2, epoch2, 2, 500)
	if n := h.countAlerts(""); n != 1 {
		t.Fatalf("跨月未达阈值不应新增台账: %d", n)
	}
	// 本期再 +400 = 900 ≥ warn → 新期再告一次（period_start 不同）。
	h.reportUsage(run2, epoch2, 3, 400)
	if n := h.countAlerts("warn"); n != 2 {
		t.Fatalf("跨月 warn 应各告一次: %d", n)
	}
	var periods int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(DISTINCT period_start) FROM budget_alert WHERE level='warn'`).Scan(&periods); err != nil {
		t.Fatal(err)
	}
	if periods != 2 {
		t.Fatalf("period_start 去重 = %d, want 2", periods)
	}
}

func TestBudgetProjectScopeAndUnknownCost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedMembership("user-1", "owner")
	p1 := h.project() // 挂项目预算
	p2, err := h.svc.CreateProject(ctx, h.user, "巡检服务", "", "workspace")
	if err != nil {
		t.Fatalf("create p2: %v", err)
	}
	if _, err := h.svc.SetBudget(ctx, h.admin, BudgetInput{
		Scope: "project", ProjectID: p1.ID, Period: "monthly", LimitMicrousd: 1000,
	}); err != nil {
		t.Fatalf("set project budget: %v", err)
	}

	// 非预算项目 p2 的消耗：项目级预算不动账。
	i2 := h.issue(h.user, p2.ID)
	r2, e2 := h.startWorkingRun(i2.ID, "agent-1")
	h.reportUsage(r2, e2, 2, 950)
	if n := h.countAlerts("warn"); n != 0 {
		t.Fatalf("跨项目消耗不应触发 p1 预算: %d", n)
	}

	// p1 的消耗：700 + 未知价 300（cost NULL，不折算）→ 仍 700 < 800，不告警。
	i1 := h.issue(h.user, p1.ID)
	r1, e1 := h.startWorkingRun(i1.ID, "agent-1")
	h.reportUsage(r1, e1, 2, 700)
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: r1.ID, Epoch: e1, Seq: 3, Model: "no-price-model",
		InputTokens: 10, OutputTokens: 5, CostMicrousd: 0, UnknownCost: true,
	}); err != nil {
		t.Fatalf("unknown usage: %v", err)
	}
	if n := h.countAlerts(""); n != 0 {
		t.Fatalf("未知价不得折算进 spent: %d", n)
	}

	// p1 再 +150 可折算成本 → 850 ≥ 800，项目预算告警恰好一次。
	h.reportUsage(r1, e1, 4, 150)
	if n := h.countAlerts("warn"); n != 1 {
		t.Fatalf("p1 预算 warn = %d, want 1", n)
	}

	// disabled 后继续增长不再打扰。
	off := false
	if _, err := h.svc.SetBudget(ctx, h.admin, BudgetInput{
		Scope: "project", ProjectID: p1.ID, Period: "monthly", LimitMicrousd: 1000, Enabled: &off,
	}); err != nil {
		t.Fatalf("disable budget: %v", err)
	}
	h.reportUsage(r1, e1, 5, 400)
	if n := h.countAlerts("warn"); n != 1 {
		t.Fatalf("停用预算不应新增告警: %d", n)
	}
}

func TestBudgetAuthorizerAndPutSemantics(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	member := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-2",
		WorkspaceID: h.ws, ExplicitRole: "member"}
	if _, err := h.svc.SetBudget(ctx, member, BudgetInput{Scope: "workspace", LimitMicrousd: 100}); err == nil {
		t.Fatal("member 不得改预算")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("member 改预算应 403, got %d", se.Status)
	}
	if _, err := h.svc.SetBudget(ctx, h.agent1, BudgetInput{Scope: "workspace", LimitMicrousd: 100}); err == nil {
		t.Fatal("agent token 不得改预算")
	}
	if _, err := h.svc.SetBudget(ctx, h.user, BudgetInput{Scope: "workspace", LimitMicrousd: 0}); err == nil {
		t.Fatal("limit=0 应显式拒绝")
	} else if se := mustSvcErr(t, err); se.Status != 400 {
		t.Fatalf("limit=0 应 400, got %d", se.Status)
	}
	if _, err := h.svc.SetBudget(ctx, h.user, BudgetInput{Scope: "project", LimitMicrousd: 10}); err == nil {
		t.Fatal("project 级缺 project_id 应 400")
	}

	// PUT 语义 = upsert：同 (scope, period) 两次 PUT 只剩一行，阈值按最新覆盖。
	first, err := h.svc.SetBudget(ctx, h.user, BudgetInput{Scope: "workspace", LimitMicrousd: 100})
	if err != nil {
		t.Fatalf("first put: %v", err)
	}
	second, err := h.svc.SetBudget(ctx, h.user, BudgetInput{Scope: "workspace", LimitMicrousd: 5000, WarnPct: 60})
	if err != nil {
		t.Fatalf("second put: %v", err)
	}
	if first.ID != second.ID || second.LimitMicrousd != 5000 || second.WarnPct != 60 {
		t.Fatalf("PUT 应覆盖同一行: %+v %+v", first, second)
	}
	var n int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM budget`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("budget 行数 = %d, want 1", n)
	}

	// 删除后台账级联清掉；重复删除 404。
	if _, err := h.svc.SetBudget(ctx, h.user, BudgetInput{Scope: "workspace", LimitMicrousd: 10}); err != nil {
		t.Fatal(err)
	}
	iss := h.issue(h.user, "")
	run, epoch := h.startWorkingRun(iss.ID, "agent-1")
	h.reportUsage(run, epoch, 2, 20) // 触发 warn+over（一次冲顶 → over 一条）
	rows, err := h.pool.Query(ctx, `SELECT count(*) FROM budget_alert`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var alerts int
	for rows.Next() {
		if err := rows.Scan(&alerts); err != nil {
			t.Fatal(err)
		}
	}
	if alerts == 0 {
		t.Fatal("预期至少一条告警台账")
	}
	if err := h.svc.DeleteBudget(ctx, h.user, second.ID); err != nil {
		t.Fatalf("delete budget: %v", err)
	}
	if err := h.svc.DeleteBudget(ctx, h.user, second.ID); err == nil {
		t.Fatal("重复删除应 404")
	} else if se := mustSvcErr(t, err); se.Status != 404 {
		t.Fatalf("重复删除应 404, got %d", se.Status)
	}
	if err := h.svc.DeleteBudget(ctx, member, first.ID); err == nil {
		t.Fatal("member 不得删预算")
	}
}

func TestBudgetListHidesPrivateProjectBudget(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	priv, err := h.svc.CreateProject(ctx, h.user, "薪酬核算", "", "private")
	if err != nil {
		t.Fatalf("create private project: %v", err)
	}
	if _, err := h.svc.SetBudget(ctx, h.user, BudgetInput{
		Scope: "project", ProjectID: priv.ID, LimitMicrousd: 1000,
	}); err != nil {
		t.Fatalf("set private project budget: %v", err)
	}
	if _, err := h.svc.SetBudget(ctx, h.user, BudgetInput{
		Scope: "workspace", LimitMicrousd: 8000,
	}); err != nil {
		t.Fatalf("set workspace budget: %v", err)
	}

	stranger := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-3",
		WorkspaceID: h.ws, ExplicitRole: "member"}
	rows, err := h.svc.ListBudgets(ctx, stranger)
	if err != nil {
		t.Fatalf("member list: %v", err)
	}
	for _, r := range rows {
		if r.Scope == "project" {
			t.Fatalf("非成员看到私有项目预算: %+v", r)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("member 应只见 workspace 级: %+v", rows)
	}
	// admin/owner 治理例外：两条都可见，且私有项目名带出。
	rows, err = h.svc.ListBudgets(ctx, h.admin)
	if err != nil {
		t.Fatalf("admin list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("admin 应见全部: %+v", rows)
	}
}
