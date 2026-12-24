package handler

// MISON-22（M5-G）：issue_context 结构化状态的传输层。
//
// 路由单独成文件（与 MISON-14 同一手法）：routes.go 是并行 issue 撞过的热点，
// 这里只在 Register 末尾挂一行，且 h.domain 为空时不挂。
// 鉴权全部复用 h.Require -> authz.Gate 单点：读随 issue 可读性（VerbRead），
// 写只放 user（authz.VerbContextWrite 的 actorsFor 只有 user）；私有项目的可见性
// 收紧在服务层 guardIssue 里做，不在这里另写一套 project 权限判定。

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

func (h *Handler) registerIssueContext(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/issues/{id}/context", guard(authz.VerbRead, "issue_context", h.getIssueContext))
	mux.HandleFunc("PATCH /api/v1/issues/{id}/context",
		guard(authz.VerbContextWrite, "issue_context", h.patchIssueContext))
}

type issueContextView struct {
	IssueID       string          `json:"issue_id"`
	WorkspaceID   string          `json:"workspace_id"`
	Revision      int32           `json:"revision"`
	SchemaVersion int             `json:"schema_version"`
	State         json.RawMessage `json:"state"`
	UpdatedByType string          `json:"updated_by_type,omitempty"`
	UpdatedBy     string          `json:"updated_by,omitempty"`
	UpdatedAt     *string         `json:"updated_at,omitempty"`
	// Summary 是服务端注入 harness prompt 的那段摘要（同一渲染函数），Web 端据此
	// 展示"下一轮 run 实际会看到什么"，不必自己再拼一套。
	Summary          string `json:"summary"`
	SummaryTruncated bool   `json:"summary_truncated,omitempty"`
	SummaryMaxRunes  int    `json:"summary_max_runes"`
	// Unchanged 报告这次 PATCH 与存量等价（因此没有涨 revision）。
	Unchanged bool `json:"unchanged,omitempty"`
}

func toIssueContext(v service.IssueContextView) issueContextView {
	summary, truncated := v.State.Summary(service.ContextSummaryMaxRunes)
	return issueContextView{
		IssueID: v.Row.IssueID, WorkspaceID: v.Row.WorkspaceID,
		Revision: v.Row.Revision, SchemaVersion: v.State.SchemaVersion,
		State:         json.RawMessage(v.Row.State),
		UpdatedByType: nz(v.Row.UpdatedByType), UpdatedBy: nz(v.Row.UpdatedBy),
		UpdatedAt: ts(v.Row.UpdatedAt),
		Summary:   summary, SummaryTruncated: truncated,
		SummaryMaxRunes: service.ContextSummaryMaxRunes,
	}
}

func (h *Handler) getIssueContext(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	view, err := h.domain.GetIssueContext(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssueContext(view))
}

// patchIssueContextReq 的 state 用 RawMessage 收：allowlist、枚举与长度上限都在
// 服务层按结构化 schema 校验（未知键显式 400，不静默丢字段）。
type patchIssueContextReq struct {
	ExpectedRevision *int32          `json:"expected_revision"`
	Reason           string          `json:"reason"`
	State            json.RawMessage `json:"state"`
}

func (h *Handler) patchIssueContext(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req patchIssueContextReq
	if !h.decode(w, r, &req) {
		return
	}
	if len(req.State) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "state_required", "要改的字段放在 state 对象里", nil)
		return
	}
	view, unchanged, err := h.domain.PatchIssueContext(r.Context(), p.Subject(), r.PathValue("id"),
		service.ContextPatchInput{ExpectedRevision: req.ExpectedRevision, Reason: req.Reason, State: req.State})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	out := toIssueContext(view)
	out.Unchanged = unchanged
	httpx.WriteJSON(w, http.StatusOK, out)
}
