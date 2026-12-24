package service

// 看板三视图与成本归因（MISON-12 / SPEC-P1-01 §4-11、§6）：
// 在跑 / 待评审 / 阻塞 + 按 issue|agent|project 的成本聚合。
// 只读，workspace 强制过滤；成本口径 = run_usage.cost_microusd 之和
// （daemon 上报时已按 provider×price 折算，unknown_cost 单独标记不折算）。
// MISON-29（SPEC-P1-01 §4-1）：聚合按调用者成员关系收窄——私有项目的
// run 计数、issue 标题与项目名对非成员不可见；owner/admin 治理例外沿用
// viewerArgs 单点，agent 按 project_member(member_type=agent) 命中。

import (
	"context"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// RunBrief 是看板卡片所需的最小 run 投影（含归因与成本）。
type RunBrief struct {
	RunID         string  `json:"run_id"`
	State         string  `json:"state"`
	IssueID       string  `json:"issue_id"`
	IssueNumber   int64   `json:"issue_number"`
	IssueTitle    string  `json:"issue_title"`
	AgentID       string  `json:"agent_id"`
	AgentName     string  `json:"agent_name,omitempty"`
	Attempt       int32   `json:"attempt"`
	HeadSHA       *string `json:"head_sha,omitempty"`
	DeferReason   *string `json:"defer_reason,omitempty"`
	LastErrorCode *string `json:"last_error_code,omitempty"`
	CreatedAt     string  `json:"created_at"`
	StartedAt     *string `json:"started_at,omitempty"`
	InTok         int64   `json:"in_tok"`
	OutTok        int64   `json:"out_tok"`
	CostMicrousd  *int64  `json:"cost_microusd,omitempty"`
	UnknownCost   bool    `json:"unknown_cost"`
}

// DashboardView 是三视图看板的响应体。
type DashboardView struct {
	GeneratedAt string     `json:"generated_at"`
	Active      []RunBrief `json:"active"`
	Review      []RunBrief `json:"awaiting_review"`
	Blocked     []RunBrief `json:"blocked"`
	TotalRuns   int        `json:"total_runs"`
}

// Dashboard 读当前空间的看板最小集：queued/deferred/claimed/preparing/working/...
// 归"在跑"，review 归"待评审"，blocked（含 inquire 等待与证据缺口）归"阻塞"。
func (s *Service) Dashboard(ctx context.Context, sub authz.Subject) (DashboardView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return DashboardView{}, err
	}
	if err := s.authorize(ctx, sub, "read", "run", ""); err != nil {
		return DashboardView{}, err
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	rows, err := s.q().ListDashboardRuns(ctx, sqlc.ListDashboardRunsParams{
		WorkspaceID: wsID, ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return DashboardView{}, newError(httpStatusInternal, "list_dashboard_runs", err.Error())
	}
	view := DashboardView{
		GeneratedAt: s.now().UTC().Format(time.RFC3339),
		Active:      []RunBrief{}, Review: []RunBrief{}, Blocked: []RunBrief{},
	}
	for _, r := range rows {
		brief := RunBrief{
			RunID: r.RunID, State: r.State, IssueID: r.IssueID,
			IssueNumber: r.IssueNumber, IssueTitle: r.IssueTitle,
			AgentID: r.AgentID, Attempt: r.Attempt,
			HeadSHA: r.HeadSha, DeferReason: r.DeferReason, LastErrorCode: r.LastErrorCode,
			CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339),
			InTok:     r.InTok, OutTok: r.OutTok,
			CostMicrousd: r.CostMicrousd, UnknownCost: r.UnknownCost,
		}
		if r.AgentName != nil {
			brief.AgentName = *r.AgentName
		}
		if r.StartedAt != nil {
			v := r.StartedAt.UTC().Format(time.RFC3339)
			brief.StartedAt = &v
		}
		view.TotalRuns++
		switch r.State {
		case domain.RunReview:
			view.Review = append(view.Review, brief)
		case domain.RunBlocked:
			view.Blocked = append(view.Blocked, brief)
		default:
			view.Active = append(view.Active, brief)
		}
	}
	return view, nil
}

// UsageRow 是一行成本归因聚合。
type UsageRow struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	InTok          int64  `json:"in_tok"`
	OutTok         int64  `json:"out_tok"`
	CostMicrousd   int64  `json:"cost_microusd"`
	HasUnknownCost bool   `json:"has_unknown_cost"`
}

// Usage 按 issue|agent|project|owner 聚合 token 与成本（SPEC-P1-03 §1）。
// owner = 按人归因（MISON-18 / SPEC-P1-01 §6）：issue 创建人优先，退到真人指派人，
// 再无归未归因桶。window 支持 7d/30d/90d（空 = 全量）；未知 group/window 直接报参数错，不静默换默认。
func (s *Service) Usage(ctx context.Context, sub authz.Subject, group, window string) ([]UsageRow, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "run", ""); err != nil {
		return nil, err
	}
	switch group {
	case "issue", "agent", "project", "owner":
	default:
		return nil, errInvalid("invalid_group", "group 只能是 issue|agent|project|owner")
	}
	var since *time.Time
	if window != "" {
		w, ok := windowFromSpec(window)
		if !ok {
			return nil, errInvalid("invalid_window", "window 只能是 7d|30d|90d")
		}
		t := s.now().Add(-w)
		since = &t
	}
	const limit = int32(100)
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	var rows []UsageRow
	var aerr error
	switch group {
	case "issue":
		res, e := s.q().UsageByIssue(ctx, sqlc.UsageByIssueParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Title, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "agent":
		res, e := s.q().UsageByAgent(ctx, sqlc.UsageByAgentParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "project":
		res, e := s.q().UsageByProject(ctx, sqlc.UsageByProjectParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "owner":
		res, e := s.q().UsageByOwner(ctx, sqlc.UsageByOwnerParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			// owner_id 空串 = 未归因桶：ID 保留空串（口径诚实），Name 给展示兜底。
			name := r.OwnerName
			if r.OwnerID == "" {
				name = "未归因"
			}
			rows = append(rows, UsageRow{ID: r.OwnerID, Name: name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	}
	if aerr != nil {
		return nil, newError(httpStatusInternal, "usage_aggregate", aerr.Error())
	}
	if rows == nil {
		rows = []UsageRow{}
	}
	return rows, nil
}

func windowFromSpec(w string) (time.Duration, bool) {
	switch w {
	case "7d":
		return 7 * 24 * time.Hour, true
	case "30d":
		return 30 * 24 * time.Hour, true
	case "90d":
		return 90 * 24 * time.Hour, true
	}
	return 0, false
}
