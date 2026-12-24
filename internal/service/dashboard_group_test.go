package service

// MISON-26（M5-I）看板分组与归因的纯逻辑验收：分类口径、权威成本、
// 责任人解析与桶级不变量（sum(by_*) == total、unknown_cost 不折金额）。
// 端到端（真库行 + REST 响应 + 旧字段 golden）见 handler 包
// mison26_dashboard_grouping_pg_test.go。

import (
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func sp(s string) *string { return &s }
func si(i int64) *int64   { return &i }
func sb(b bool) *bool     { return &b }

func TestClassifyAttention(t *testing.T) {
	cases := []struct {
		name   string
		row    sqlc.ListDashboardRunsRow
		reason string
		detail string
		cap    bool
	}{
		{
			name:   "blocked_missing_evidence",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunBlocked, LastErrorCode: sp("missing_evidence")},
			reason: BlockReasonEvidence, detail: "missing_evidence",
		},
		{
			name:   "blocked_verifier_code",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunBlocked, LastErrorCode: sp("ci_not_green")},
			reason: BlockReasonEvidence, detail: "ci_not_green",
		},
		{
			name:   "blocked_inquire_code",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunBlocked, LastErrorCode: sp("inquire_awaiting_human")},
			reason: BlockReasonInquire, detail: "inquire_awaiting_human",
		},
		{
			name:   "blocked_no_code_open_question",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunBlocked, AwaitAnswer: true},
			reason: BlockReasonInquire, detail: "",
		},
		{
			name:   "blocked_no_code_no_question",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunBlocked},
			reason: BlockReasonUnknown, detail: "",
		},
		{
			name: "override_approved_still_blocked",
			row: sqlc.ListDashboardRunsRow{State: domain.RunBlocked,
				EvidenceVerifiedBy: sp(domain.VerifiedByHuman), LastErrorCode: sp("ci_not_green")},
			reason: BlockReasonOverridePending, detail: "ci_not_green",
		},
		{
			name:   "deferred_capacity",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunDeferred, DeferReason: sp("no_runtime_capacity")},
			reason: BlockReasonDeferred, detail: "no_runtime_capacity", cap: true,
		},
		{
			name:   "orphaned_lease",
			row:    sqlc.ListDashboardRunsRow{State: domain.RunOrphaned},
			reason: BlockReasonLeaseReclaimed, detail: "lease_expired", cap: true,
		},
		{name: "working_not_attributed", row: sqlc.ListDashboardRunsRow{State: domain.RunWorking}},
		{name: "review_not_attributed", row: sqlc.ListDashboardRunsRow{State: domain.RunReview}},
		{name: "queued_not_attributed", row: sqlc.ListDashboardRunsRow{State: domain.RunQueued}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.row
			reason, detail, capacity := classifyAttention(&r)
			if reason != tc.reason || detail != tc.detail || capacity != tc.cap {
				t.Fatalf("classify = (%q,%q,%v), want (%q,%q,%v)", reason, detail, capacity, tc.reason, tc.detail, tc.cap)
			}
		})
	}
}

func TestAuthoritativeRunCost(t *testing.T) {
	cases := []struct {
		name    string
		row     sqlc.ListDashboardRunsRow
		wantNil bool
		want    int64
		unknown bool
		status  string
	}{
		{
			name: "no_check_falls_back_to_reported",
			row:  sqlc.ListDashboardRunsRow{CostMicrousd: si(100)},
			want: 100,
		},
		{
			name:    "no_check_no_report",
			row:     sqlc.ListDashboardRunsRow{},
			wantNil: true,
		},
		{
			name: "preview_check_does_not_flip",
			row: sqlc.ListDashboardRunsRow{CostMicrousd: si(100), CostCheckStatus: sp("unknown_cost"),
				CostCheckFinal: sb(false)},
			want: 100,
		},
		{
			name: "final_unknown_excluded_from_amount",
			row: sqlc.ListDashboardRunsRow{CostMicrousd: si(100), CostCheckStatus: sp("unknown_cost"),
				CostCheckFinal: sb(true)},
			wantNil: true, unknown: true, status: "unknown_cost",
		},
		{
			name: "final_verified_recost_wins",
			row: sqlc.ListDashboardRunsRow{CostMicrousd: si(100), CostCheckStatus: sp("cost_verified"),
				RecostMicrousd: si(90), CostCheckFinal: sb(true)},
			want: 90, status: "cost_verified",
		},
		{
			name: "final_mismatch_recost_wins",
			row: sqlc.ListDashboardRunsRow{CostMicrousd: si(100), CostCheckStatus: sp("cost_mismatch"),
				RecostMicrousd: si(80), CostCheckFinal: sb(true)},
			want: 80, status: "cost_mismatch",
		},
		{
			name: "final_verified_without_recost_keeps_reported",
			row: sqlc.ListDashboardRunsRow{CostMicrousd: si(100), CostCheckStatus: sp("cost_verified"),
				CostCheckFinal: sb(true)},
			want: 100, status: "cost_verified",
		},
		{
			name:    "reported_unknown_flag_excluded_from_amount",
			row:     sqlc.ListDashboardRunsRow{CostMicrousd: si(100), UnknownCost: true},
			wantNil: true, unknown: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.row
			c := authoritativeRunCost(&r)
			if c.unknown != tc.unknown || c.status != tc.status {
				t.Fatalf("flags = (%v,%q), want (%v,%q)", c.unknown, c.status, tc.unknown, tc.status)
			}
			switch {
			case tc.wantNil && c.cost != nil:
				t.Fatalf("cost = %d, want nil", *c.cost)
			case !tc.wantNil:
				if c.cost == nil {
					t.Fatalf("cost = nil, want %d", tc.want)
				}
				if *c.cost != tc.want {
					t.Fatalf("cost = %d, want %d", *c.cost, tc.want)
				}
			}
		})
	}
}

func TestIssueMemberAndActionOwner(t *testing.T) {
	user := string(domain.ActorUser)
	agent := string(domain.ActorAgent)
	cases := []struct {
		name    string
		row     sqlc.ListDashboardRunsRow
		wantID  string
		wantTyp string
	}{
		{
			name:   "assignee_user_wins",
			row:    sqlc.ListDashboardRunsRow{AssigneeType: &user, AssigneeID: sp("u1"), AssigneeName: sp("阿敏"), OriginatorUserID: sp("u2"), OriginatorName: sp("老板")},
			wantID: "u1", wantTyp: "user",
		},
		{
			name:   "agent_assignee_falls_to_originator",
			row:    sqlc.ListDashboardRunsRow{AssigneeType: &agent, AssigneeID: sp("agt1"), OriginatorUserID: sp("u2"), OriginatorName: sp("老板")},
			wantID: "u2", wantTyp: "user",
		},
		{
			name:   "originator_storing_agent_id_not_resolved",
			row:    sqlc.ListDashboardRunsRow{OriginatorUserID: sp("agt9")}, // join 不上 users => OriginatorName nil
			wantID: "", wantTyp: "admin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.row
			id, _ := issueMember(&r)
			if id != tc.wantID {
				t.Fatalf("issueMember id = %q, want %q", id, tc.wantID)
			}
			owner := actionOwner(&r, false)
			if owner.Type != tc.wantTyp {
				t.Fatalf("owner type = %q, want %q", owner.Type, tc.wantTyp)
			}
			if cap := actionOwner(&r, true); cap.Type != "admin" {
				t.Fatalf("capacity owner must be admin, got %q", cap.Type)
			}
		})
	}
}

// TestBucketAccInvariants 钉住桶级不变量：sum(by_agent)==sum(by_member)==total、
// unknown_cost 行计数量不折金额、blocked 桶 sum(by_reason)==total、
// active 桶 by_reason 只覆盖 deferred/orphaned、排序确定性。
func TestBucketAccInvariants(t *testing.T) {
	mk := func(id, state, agentID string, cost *int64, unknown bool, lastErr *string) *sqlc.ListDashboardRunsRow {
		return &sqlc.ListDashboardRunsRow{
			RunID: id, State: state, IssueID: "iss_" + id, AgentID: agentID,
			OriginatorUserID: sp("u1"), OriginatorName: sp("小美"),
			CostMicrousd: cost, UnknownCost: unknown, LastErrorCode: lastErr,
			CreatedAt: time.Now(),
		}
	}
	rows := []*sqlc.ListDashboardRunsRow{
		mk("run_a", domain.RunWorking, "agt1", si(100), false, nil),
		mk("run_b", domain.RunDeferred, "agt2", si(200), false, nil),
		mk("run_c", domain.RunOrphaned, "agt2", nil, true, nil),
		mk("run_d", domain.RunBlocked, "agt1", si(300), false, sp("missing_evidence")),
		mk("run_e", domain.RunBlocked, "agt3", si(400), true, nil), // 上报 unknown
	}
	rows[1].DeferReason = sp("no_runtime_capacity")

	acc := newBucketAcc(true)
	for _, r := range rows {
		brief := &RunBrief{}
		if reason, detail, capacity := classifyAttention(r); reason != "" {
			brief.BlockReason, brief.BlockReasonCode = reason, detail
			brief.ActionOwner = actionOwner(r, capacity)
		}
		acc.add(authoritativeRunCost(r), r, brief)
	}
	g := acc.finish()

	if g.Total != int64(len(rows)) {
		t.Fatalf("total = %d", g.Total)
	}
	var sumA, sumM int64
	for _, s := range g.ByAgent {
		sumA += s.Runs
	}
	for _, s := range g.ByMember {
		sumM += s.Runs
	}
	if sumA != g.Total || sumM != g.Total {
		t.Fatalf("sum(by_agent)=%d sum(by_member)=%d total=%d", sumA, sumM, g.Total)
	}
	// 金额（unknown 一律不折）：100+200+300；run_c 无金额、run_e 上报 unknown 都不计。
	// unknown 计数：run_c 与 run_e 共 2。
	if g.CostMicrousd != 100+200+300 {
		t.Fatalf("cost = %d", g.CostMicrousd)
	}
	if g.UnknownCostRuns != 2 {
		t.Fatalf("unknown runs = %d, want 2 (run_c 上报无金额不算? run_c unknown=false)", g.UnknownCostRuns)
	}
	// by_reason 不含 working 行。
	var sumR int64
	for _, rs := range g.ByReason {
		sumR += rs.Runs
	}
	if sumR != 4 {
		t.Fatalf("sum(by_reason) = %d, want 4 (blocked2+deferred1+orphaned1)", sumR)
	}
	// 确定性排序：runs DESC，同计数按 id ASC（agt1/agt2 各 2、agt3 1）。
	if len(g.ByAgent) != 3 || g.ByAgent[0].ID != "agt1" || g.ByAgent[1].ID != "agt2" || g.ByAgent[2].ID != "agt3" {
		t.Fatalf("agent order = %+v", g.ByAgent)
	}
	if g.ByAgent[0].Runs != 2 || g.ByAgent[1].Runs != 2 || g.ByAgent[2].Runs != 1 {
		t.Fatalf("agent counts = %+v", g.ByAgent)
	}
}
