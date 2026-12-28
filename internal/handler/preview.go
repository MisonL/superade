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
	// MISON-48：verify 铸 HMAC secret、写 repo_webhook 验签配置、拿仓库真实凭据外呼
	// 宿主——属外部入站验签信任面（ADR-019 点名），与飞书集成配置同收 integration.manage：
	// 仅 workspace owner/admin 的真人，agent token 一律 403。
	mux.HandleFunc("POST /api/v1/repos/{id}/verify", guard(authz.VerbIntegrationManage, "repo", h.verifyRepo))
	mux.HandleFunc("GET /api/v1/prs/{id}/diff", guard(authz.VerbRead, "pr", h.prDiff))
	// 最小配置面（Web 派 run 需要 agent/runtime 可见性）。
	mux.HandleFunc("POST /api/v1/agents", guard(authz.VerbCreate, "agent", h.createAgent))
	// MISON-39 返修：harness 配置面（验收门异构判定的信任根，"" =清除）。按
	// gate.trust_config 收紧——仅 workspace owner/admin 的真人可写，agent token 403。
	mux.HandleFunc("PATCH /api/v1/agents/{id}", guard(authz.VerbGateTrust, "agent", h.updateAgentHarness))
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
		Name         string  `json:"name"`
		Model        string  `json:"model"`
		Instructions string  `json:"instructions"`
		Visibility   string  `json:"visibility"`
		Harness      *string `json:"harness"` // MISON-39：验收门异构判定依据，建后可经 PATCH 改
	}
	if !h.decode(w, r, &req) {
		return
	}
	a, err := h.domain.CreateAgent(r.Context(), p.Subject(), service.CreateAgentInput{
		Name: req.Name, Model: req.Model, Instructions: req.Instructions, Visibility: req.Visibility,
		Harness: dereq(req.Harness),
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"id": a.ID, "name": a.Name, "visibility": a.Visibility, "harness": nz(a.Harness),
	})
}

// updateAgentHarness PATCH /api/v1/agents/{id} {"harness":"codex"}（空串=清除）。
// MISON-39 返修：harness 是 Verifier 资格数据，只有本空间配置者能改。
func (h *Handler) updateAgentHarness(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req struct {
		Harness *string `json:"harness"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	if req.Harness == nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "harness 必填（空串=清除）", nil)
		return
	}
	a, err := h.domain.SetAgentHarness(r.Context(), p.Subject(), r.PathValue("id"), *req.Harness)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id": a.ID, "name": a.Name, "harness": nz(a.Harness),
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
