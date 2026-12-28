package handler

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

type issueReq struct {
	ProjectID    string `json:"project_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Status       string `json:"status"`
	Priority     string `json:"priority"`
	Acceptance   string `json:"acceptance"`
	CIMode       string `json:"ci_mode"`
	AssigneeType string `json:"assignee_type"`
	AssigneeID   string `json:"assignee_id"`
	// MISON-48：source 不再从请求体收。im/webhook/autopilot 是服务端对「这条 issue
	// 从哪个入口进来」的认定，只能由对应服务端流程自己落（入站建单 createIssueInTx、
	// 门返工单）；HTTP 建单一律 manual。请求体带 source 会被未知字段拒绝。
}

func (h *Handler) createIssue(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req issueReq
	if !h.decode(w, r, &req) {
		return
	}
	iss, err := h.domain.CreateIssue(r.Context(), sub, service.CreateIssueInput{
		ProjectID: req.ProjectID, Title: req.Title, Description: req.Description,
		Status: req.Status, Priority: req.Priority, Acceptance: req.Acceptance,
		CIMode:   req.CIMode, // source 留空：服务端按入口落 manual
		Assignee: service.AssigneeInput{Type: req.AssigneeType, ID: req.AssigneeID},
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toIssue(iss))
}

func (h *Handler) getIssue(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	iss, err := h.domain.GetIssue(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssue(iss))
}

func (h *Handler) listIssues(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListIssues(r.Context(), sub,
		queryStr(r, "project_id"), queryStr(r, "status"), queryStr(r, "assignee_id"),
		queryStr(r, "q"), queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rowsToIssues(rows)})
}

func (h *Handler) updateIssue(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req issueReq
	if !h.decode(w, r, &req) {
		return
	}
	iss, err := h.domain.UpdateIssue(r.Context(), sub, r.PathValue("id"), service.CreateIssueInput{
		ProjectID: req.ProjectID, Title: req.Title, Description: req.Description,
		Priority: req.Priority, Acceptance: req.Acceptance, CIMode: req.CIMode,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssue(iss))
}

func (h *Handler) deleteIssue(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	iss, err := h.domain.DeleteIssue(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssue(iss))
}

type statusReq struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (h *Handler) setIssueStatus(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req statusReq
	if !h.decode(w, r, &req) {
		return
	}
	iss, err := h.domain.SetIssueStatus(r.Context(), sub, r.PathValue("id"), req.Status, req.Reason)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssue(iss))
}

type assignReq struct {
	AssigneeType string `json:"assignee_type"`
	AssigneeID   string `json:"assignee_id"`
	Reason       string `json:"reason"`
}

func (h *Handler) assignIssue(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req assignReq
	if !h.decode(w, r, &req) {
		return
	}
	iss, err := h.domain.AssignIssue(r.Context(), sub, r.PathValue("id"),
		service.AssigneeInput{Type: req.AssigneeType, ID: req.AssigneeID}, req.Reason)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toIssue(iss))
}

// --- comment + trigger_outcome ---

type mentionReq struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type commentReq struct {
	Content    string       `json:"content"`
	ParentID   string       `json:"parent_id"`
	Intent     string       `json:"intent"`
	Mentions   []mentionReq `json:"mentions"`
	SteerRunID string       `json:"steer_run_id"`
	Reason     string       `json:"reason"`
}

func (h *Handler) createComment(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req commentReq
	if !h.decode(w, r, &req) {
		return
	}
	in := service.CreateCommentInput{
		IssueID: r.PathValue("id"), Content: req.Content, ParentID: req.ParentID,
		Intent: req.Intent, SteerRunID: req.SteerRunID, Reason: req.Reason,
	}
	for _, m := range req.Mentions {
		in.Mentions = append(in.Mentions, service.MentionInput{Kind: m.Kind, ID: m.ID})
	}
	res, err := h.domain.CreateComment(r.Context(), sub, in)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, commentResultView{
		Comment:  toComment(res.Comment),
		Runs:     runsToViews(r.Context(), h, sub, res.Runs),
		Outcomes: outcomesToViews(res.Outcomes),
	})
}

type commentResultView struct {
	Comment  commentView   `json:"comment"`
	Runs     []runView     `json:"runs,omitempty"`
	Outcomes []outcomeView `json:"trigger_outcomes,omitempty"`
}

func (h *Handler) listComments(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListComments(r.Context(), sub, r.PathValue("id"),
		queryStr(r, "q"), queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]commentView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toComment(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) getComment(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	cm, err := h.domain.GetComment(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toComment(cm))
}

func (h *Handler) updateComment(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req commentReq
	if !h.decode(w, r, &req) {
		return
	}
	cm, err := h.domain.UpdateComment(r.Context(), sub, r.PathValue("id"), req.Content)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toComment(cm))
}

func (h *Handler) deleteComment(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	cm, err := h.domain.DeleteComment(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toComment(cm))
}

func (h *Handler) listTriggerOutcomes(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListTriggerOutcomesByComment(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": outcomesToViews(rows)})
}

func outcomesToViews(rows []sqlc.TriggerOutcome) []outcomeView {
	items := make([]outcomeView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toOutcome(x))
	}
	return items
}
