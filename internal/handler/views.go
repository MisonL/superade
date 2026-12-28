package handler

import (
	"encoding/json"
	"time"

	"github.com/superade/superade/internal/store/sqlc"
)

// 视图层：把 sqlc 行转成对外 JSON。时间统一 RFC3339Nano(UTC)，
// 与审计链哈希里的形态一致，避免同一时刻两种写法。

func ts(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	return &v
}

func tsp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nz(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

type workspaceView struct {
	ID          string          `json:"id"`
	Slug        string          `json:"slug"`
	DisplayName string          `json:"display_name"`
	Settings    json.RawMessage `json:"settings,omitempty"`
	CreatedAt   *string         `json:"created_at,omitempty"`
}

func toWorkspace(w sqlc.Workspace) workspaceView {
	return workspaceView{
		ID: w.ID, Slug: w.Slug, DisplayName: w.DisplayName,
		Settings: json.RawMessage(w.Settings), CreatedAt: ts(w.CreatedAt),
	}
}

type projectView struct {
	ID              string  `json:"id"`
	WorkspaceID     string  `json:"workspace_id"`
	Name            string  `json:"name"`
	Slug            string  `json:"slug"`
	Visibility      string  `json:"visibility"`
	CreatedBy       string  `json:"created_by,omitempty"`
	CreatedAt       *string `json:"created_at,omitempty"`
	VerifierAgentID string  `json:"verifier_agent_id,omitempty"`
}

func toProject(p sqlc.Project) projectView {
	return projectView{
		ID: p.ID, WorkspaceID: p.WorkspaceID, Name: p.Name, Slug: p.Slug,
		Visibility: p.Visibility, CreatedBy: nz(p.CreatedBy), CreatedAt: ts(p.CreatedAt),
		VerifierAgentID: nz(p.VerifierAgentID),
	}
}

type issueView struct {
	ID              string  `json:"id"`
	WorkspaceID     string  `json:"workspace_id"`
	Number          int64   `json:"number"`
	Title           string  `json:"title"`
	Description     string  `json:"description"`
	Status          string  `json:"status"`
	AssigneeType    string  `json:"assignee_type,omitempty"`
	AssigneeID      string  `json:"assignee_id,omitempty"`
	ProjectID       string  `json:"project_id,omitempty"`
	Priority        string  `json:"priority,omitempty"`
	Acceptance      string  `json:"acceptance,omitempty"`
	CIMode          string  `json:"ci_mode"`
	Source          string  `json:"source"`
	ReviewRequested *string `json:"review_requested_at,omitempty"`
	CreatedAt       *string `json:"created_at,omitempty"`
	UpdatedAt       *string `json:"updated_at,omitempty"`
}

func toIssue(i sqlc.Issue) issueView {
	return issueView{
		ID: i.ID, WorkspaceID: i.WorkspaceID, Number: i.Number, Title: i.Title,
		Description: i.Description, Status: i.Status,
		AssigneeType: nz(i.AssigneeType), AssigneeID: nz(i.AssigneeID),
		ProjectID: nz(i.ProjectID), Priority: nz(i.Priority),
		Acceptance: i.Acceptance, CIMode: i.CiMode, Source: i.Source,
		ReviewRequested: tsp(i.ReviewRequestedAt),
		CreatedAt:       ts(i.CreatedAt), UpdatedAt: ts(i.UpdatedAt),
	}
}

type commentView struct {
	ID          string          `json:"id"`
	WorkspaceID string          `json:"workspace_id"`
	IssueID     string          `json:"issue_id"`
	ParentID    string          `json:"parent_id,omitempty"`
	AuthorType  string          `json:"author_type"`
	AuthorID    string          `json:"author_id"`
	Content     string          `json:"content"`
	Source      string          `json:"source"`
	Intent      string          `json:"intent,omitempty"`
	Mentions    json.RawMessage `json:"mentions,omitempty"`
	SteerRunID  string          `json:"steer_run_id,omitempty"`
	CreatedAt   *string         `json:"created_at,omitempty"`
}

func toComment(c sqlc.Comment) commentView {
	return commentView{
		ID: c.ID, WorkspaceID: c.WorkspaceID, IssueID: c.IssueID, ParentID: nz(c.ParentID),
		AuthorType: c.AuthorType, AuthorID: c.AuthorID, Content: c.Content,
		Source: c.Source, Intent: nz(c.Intent), Mentions: json.RawMessage(c.Mentions),
		SteerRunID: nz(c.SteerRunID), CreatedAt: ts(c.CreatedAt),
	}
}

type outcomeView struct {
	ID         string  `json:"id"`
	CommentID  string  `json:"comment_id"`
	Intent     string  `json:"intent"`
	TargetKind string  `json:"target_kind"`
	TargetID   string  `json:"target_id"`
	Outcome    string  `json:"outcome"`
	ReasonCode string  `json:"reason_code,omitempty"`
	CreatedAt  *string `json:"created_at,omitempty"`
}

func toOutcome(t sqlc.TriggerOutcome) outcomeView {
	return outcomeView{
		ID: t.ID, CommentID: t.CommentID, Intent: t.Intent, TargetKind: t.TargetKind,
		TargetID: t.TargetID, Outcome: t.Outcome, ReasonCode: nz(t.ReasonCode),
		CreatedAt: ts(t.CreatedAt),
	}
}

type runView struct {
	ID                 string          `json:"id"`
	WorkspaceID        string          `json:"workspace_id"`
	IssueID            string          `json:"issue_id"`
	AgentID            string          `json:"agent_id"`
	RuntimeID          string          `json:"runtime_id,omitempty"`
	UnitID             string          `json:"unit_id,omitempty"`
	TriggerCommentID   string          `json:"trigger_comment_id,omitempty"`
	State              string          `json:"state"`
	Attempt            int32           `json:"attempt"`
	MaxAttempts        int32           `json:"max_attempts"`
	CIMode             string          `json:"ci_mode"`
	HeadSHA            string          `json:"head_sha,omitempty"`
	Evidence           json.RawMessage `json:"evidence,omitempty"`
	EvidenceVerifiedBy string          `json:"evidence_verified_by,omitempty"`
	EvidenceHeadSHA    string          `json:"evidence_head_sha,omitempty"`
	LastErrorCode      string          `json:"last_error_code,omitempty"`
	DeferReason        string          `json:"defer_reason,omitempty"`
	LeaseEpoch         int64           `json:"lease_epoch,omitempty"`
	LeaseExpiresAt     *string         `json:"lease_expires_at,omitempty"`
	AllowedNext        []string        `json:"allowed_next_states,omitempty"`
	ReviewRequestedAt  *string         `json:"review_requested_at,omitempty"`
	StartedAt          *string         `json:"started_at,omitempty"`
	EndedAt            *string         `json:"ended_at,omitempty"`
	CreatedAt          *string         `json:"created_at,omitempty"`
	UpdatedAt          *string         `json:"updated_at,omitempty"`
}

// toRun 转 run 视图。showLease 报告租约信息（epoch/到期）是否随视图外发：
// MISON-47 之后 run 视图对非归属 agent 隐藏 lease_*——epoch 是占用态写入的围栏凭据，
// 列表/详情曾是"接管他人 run"的输入来源。人类 actor 照旧可见（运维与看板需要）。
func toRun(r sqlc.Run, lease sqlc.Lease, showLease bool) runView {
	v := runView{
		ID: r.ID, WorkspaceID: r.WorkspaceID, IssueID: r.IssueID, AgentID: r.AgentID,
		RuntimeID: nz(r.RuntimeID), UnitID: nz(r.UnitID), TriggerCommentID: nz(r.TriggerCommentID),
		State: r.State, Attempt: r.Attempt, MaxAttempts: r.MaxAttempts, CIMode: r.CiMode,
		HeadSHA: nz(r.HeadSha), Evidence: json.RawMessage(r.Evidence),
		EvidenceVerifiedBy: nz(r.EvidenceVerifiedBy), EvidenceHeadSHA: nz(r.EvidenceHeadSha),
		LastErrorCode: nz(r.LastErrorCode), DeferReason: nz(r.DeferReason),
		ReviewRequestedAt: tsp(r.ReviewRequestedAt),
		AllowedNext:       nextStates(r.State),
		StartedAt:         tsp(r.StartedAt), EndedAt: tsp(r.EndedAt),
		CreatedAt: ts(r.CreatedAt), UpdatedAt: ts(r.UpdatedAt),
	}
	if showLease {
		v.LeaseEpoch = lease.Epoch
		if !lease.ExpiresAt.IsZero() {
			v.LeaseExpiresAt = ts(lease.ExpiresAt)
		}
	}
	return v
}

type decisionView struct {
	ID         string  `json:"id"`
	RunID      string  `json:"run_id"`
	ReviewerID string  `json:"reviewer_id"`
	Decision   string  `json:"decision"`
	Reason     string  `json:"reason,omitempty"`
	HeadSHA    string  `json:"head_sha,omitempty"`
	DecidedAt  *string `json:"decided_at,omitempty"`
}

func toDecision(d sqlc.ReviewDecision) decisionView {
	return decisionView{
		ID: d.ID, RunID: d.RunID, ReviewerID: d.ReviewerID, Decision: d.Decision,
		Reason: d.Reason, HeadSHA: d.HeadSha, DecidedAt: ts(d.DecidedAt),
	}
}

type statusView struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

func toStatus(st sqlc.IssueStatus) statusView {
	return statusView{Key: st.Key, Name: st.Name, Category: st.Category}
}

type eventView struct {
	Seq int64 `json:"seq"`
	// Src 区分两条 seq 流（daemon 转录 / server 注入，0004 分区）。transcript 端点
	// 的增量字段：老客户端忽略即可，前端合并时间线时必须用它辨流。
	Src       string          `json:"src"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt *string         `json:"created_at,omitempty"`
}

func toEvent(e sqlc.RunEvent) eventView {
	return eventView{
		Seq: e.Seq, Src: e.Src, Kind: e.Kind, Payload: json.RawMessage(e.Payload), CreatedAt: ts(e.CreatedAt),
	}
}

type prView struct {
	ID              string  `json:"id"`
	WorkspaceID     string  `json:"workspace_id"`
	RunID           string  `json:"run_id,omitempty"`
	RepoID          string  `json:"repo_id"`
	Number          int64   `json:"number"`
	URL             string  `json:"url"`
	HeadSHA         string  `json:"head_sha"`
	BaseSHA         string  `json:"base_sha,omitempty"`
	ReviewState     string  `json:"review_state"`
	Merged          bool    `json:"merged"`
	MergedAt        *string `json:"merged_at,omitempty"`
	MergedBy        string  `json:"merged_by,omitempty"`
	HeadSHAVerified bool    `json:"head_sha_verified"`
	CreatedAt       *string `json:"created_at,omitempty"`
	// MISON-39（ADR-019）：验收门分级快照（standard|critical|unknown，登记时判定）。
	GateClass        string          `json:"gate_class,omitempty"`
	GateCategories   json.RawMessage `json:"gate_categories,omitempty"`
	GateClassifiedAt *string         `json:"gate_classified_at,omitempty"`
	// MISON-43：来历与状态回流快照。Source=rest|daemon（生命周期行写入面）；
	// CiState/MergeStatus 只由服务端 VCS 读回写；SyncedAt 是最近一次读回时间。
	Source         string  `json:"source"`
	CiState        string  `json:"ci_state,omitempty"`
	MergeStatus    string  `json:"merge_status,omitempty"`
	GateRequestDue bool    `json:"gate_request_due,omitempty"`
	SyncedAt       *string `json:"synced_at,omitempty"`
}

func toPR(p sqlc.PrRef) prView {
	return prView{
		ID: p.ID, WorkspaceID: p.WorkspaceID, RunID: nz(p.RunID), RepoID: p.RepoID,
		Number: p.Number, URL: p.Url, HeadSHA: p.HeadSha, BaseSHA: nz(p.BaseSha),
		ReviewState: p.ReviewState, Merged: p.Merged, MergedAt: tsp(p.MergedAt),
		MergedBy: nz(p.MergedBy), HeadSHAVerified: p.HeadShaVerified, CreatedAt: ts(p.CreatedAt),
		GateClass: nz(p.GateClass), GateCategories: json.RawMessage(p.GateCategories),
		GateClassifiedAt: tsp(p.GateClassifiedAt),
		Source:           p.Source, CiState: nz(p.CiState), MergeStatus: nz(p.MergeStatus),
		GateRequestDue: p.GateRequestDue, SyncedAt: tsp(p.SyncedAt),
	}
}

type unitView struct {
	ID           string  `json:"id"`
	WorkspaceID  string  `json:"workspace_id"`
	RunID        string  `json:"run_id,omitempty"`
	RepoID       string  `json:"repo_id,omitempty"`
	Kind         string  `json:"kind"`
	Branch       string  `json:"branch,omitempty"`
	Path         string  `json:"path,omitempty"`
	ParentUnitID string  `json:"parent_unit_id,omitempty"`
	Status       string  `json:"status"`
	LastActiveAt *string `json:"last_active_at,omitempty"`
	RecycledAt   *string `json:"recycled_at,omitempty"`
	CreatedAt    *string `json:"created_at,omitempty"`
}

func toUnit(u sqlc.WorkspaceUnit) unitView {
	return unitView{
		ID: u.ID, WorkspaceID: u.WorkspaceID, RunID: nz(u.RunID), RepoID: nz(u.RepoID),
		Kind: u.Kind, Branch: nz(u.Branch), Path: nz(u.Path), ParentUnitID: nz(u.ParentUnitID),
		Status: u.Status, LastActiveAt: tsp(u.LastActiveAt), RecycledAt: tsp(u.RecycledAt),
		CreatedAt: ts(u.CreatedAt),
	}
}
