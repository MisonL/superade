package handler

// trigger-preview / mention-candidates（MISON-12 / SPEC-P1-03 §5）：
// 发布前回答"谁会跑 + reason_code"，判定与写路径共用 domain 推导（见 service/preview.go）。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

type previewReq struct {
	Body             string                 `json:"body"`
	Mentions         []service.MentionInput `json:"mentions"`
	Intent           string                 `json:"intent"`
	SteerRunID       string                 `json:"steer_run_id"`
	EditingCommentID string                 `json:"editing_comment_id"`
}

func (h *Handler) triggerPreview(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req previewReq
	if !h.decode(w, r, &req) {
		return
	}
	res, err := h.domain.PreviewCommentTriggers(r.Context(), p.Subject(), r.PathValue("id"), service.PreviewInput{
		Body: req.Body, Mentions: req.Mentions, Intent: req.Intent,
		SteerRunID: req.SteerRunID, EditingCommentID: req.EditingCommentID,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) mentionCandidates(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.MentionCandidates(r.Context(), p.Subject(), queryStr(r, "q"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"candidates": rows})
}

// registerCollab 挂 MISON-12 的协作与看板路由（guard 语义与 RegisterDomain 一致）。
func (h *Handler) registerCollab(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("POST /api/v1/issues/{id}/comments/trigger-preview", guard(authz.VerbRead, "comment", h.triggerPreview))
	mux.HandleFunc("GET /api/v1/mention-candidates", guard(authz.VerbRead, "issue", h.mentionCandidates))
	mux.HandleFunc("GET /api/v1/dashboard/progress", guard(authz.VerbRead, "run", h.dashboardProgress))
	mux.HandleFunc("GET /api/v1/usage", guard(authz.VerbRead, "run", h.usageAggregate))
	mux.HandleFunc("POST /api/v1/repos/{id}/verify", guard(authz.VerbUpdate, "repo", h.verifyRepo))
	mux.HandleFunc("GET /api/v1/prs/{id}/diff", guard(authz.VerbRead, "pr", h.prDiff))
	// 最小配置面（Web 派 run 需要 agent/runtime 可见性）。
	mux.HandleFunc("POST /api/v1/agents", guard(authz.VerbCreate, "agent", h.createAgent))
	mux.HandleFunc("GET /api/v1/agents", guard(authz.VerbRead, "agent", h.listAgents))
	mux.HandleFunc("GET /api/v1/runtimes", guard(authz.VerbRead, "runtime", h.listRuntimes))
}

func (h *Handler) verifyRepo(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	out, err := h.domain.VerifyRepo(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) createAgent(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req struct {
		Name         string `json:"name"`
		Model        string `json:"model"`
		Instructions string `json:"instructions"`
		Visibility   string `json:"visibility"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	a, err := h.domain.CreateAgent(r.Context(), p.Subject(), service.CreateAgentInput{
		Name: req.Name, Model: req.Model, Instructions: req.Instructions, Visibility: req.Visibility,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"id": a.ID, "name": a.Name, "visibility": a.Visibility,
	})
}

func (h *Handler) listAgents(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListAgents(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rows})
}

func (h *Handler) listRuntimes(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListRuntimes(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rows})
}
