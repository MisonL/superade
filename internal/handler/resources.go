package handler

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

// --- workspace ---

type createWorkspaceReq struct {
	Slug        string         `json:"slug"`
	DisplayName string         `json:"display_name"`
	Settings    map[string]any `json:"settings"`
}

func (h *Handler) createWorkspace(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req createWorkspaceReq
	if !h.decode(w, r, &req) {
		return
	}
	ws, err := h.domain.CreateWorkspace(r.Context(), sub, service.CreateWorkspaceInput{
		Slug: req.Slug, DisplayName: req.DisplayName, Settings: req.Settings,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toWorkspace(ws))
}

func (h *Handler) getWorkspace(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	ws, err := h.domain.GetWorkspace(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toWorkspace(ws))
}

func (h *Handler) listWorkspaces(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListWorkspaces(r.Context(), sub, queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]workspaceView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toWorkspace(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type updateWorkspaceReq struct {
	DisplayName *string        `json:"display_name"`
	Settings    map[string]any `json:"settings"`
}

func (h *Handler) updateWorkspace(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	// 路径 id 与作用域必须一致：避免拿 A 的身份改 B。
	id := r.PathValue("id")
	if id != "" && id != sub.WorkspaceID {
		h.mapDomainError(r.Context(), w, service.NewForbidden("cross_workspace", "只能操作自己作用域内的 workspace"))
		return
	}
	var req updateWorkspaceReq
	if !h.decode(w, r, &req) {
		return
	}
	ws, err := h.domain.UpdateWorkspace(r.Context(), sub, service.UpdateWorkspaceInput{
		DisplayName: req.DisplayName, Settings: req.Settings,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toWorkspace(ws))
}

func (h *Handler) deleteWorkspace(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	id := r.PathValue("id")
	if id != "" && id != sub.WorkspaceID {
		h.mapDomainError(r.Context(), w, service.NewForbidden("cross_workspace", "只能操作自己作用域内的 workspace"))
		return
	}
	ws, err := h.domain.DeleteWorkspace(r.Context(), sub)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toWorkspace(ws))
}

func (h *Handler) listIssueStatuses(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListIssueStatuses(r.Context(), sub)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]statusView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toStatus(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// --- project ---

type projectReq struct {
	Name       string  `json:"name"`
	Slug       string  `json:"slug"`
	Visibility *string `json:"visibility"`
	// VerifierAgentID 三态（MISON-39 返修）：缺省=不动；"" =清除指派；id=设置。
	VerifierAgentID *string `json:"verifier_agent_id"`
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req projectReq
	if !h.decode(w, r, &req) {
		return
	}
	proj, err := h.domain.CreateProject(r.Context(), sub, req.Name, req.Slug, dereq(req.Visibility))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toProject(proj))
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	proj, err := h.domain.GetProject(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProject(proj))
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListProjects(r.Context(), sub, queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]projectView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toProject(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) updateProject(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req projectReq
	if !h.decode(w, r, &req) {
		return
	}
	proj, err := h.domain.UpdateProject(r.Context(), sub, r.PathValue("id"),
		nameOrEmpty(req.Name), req.Visibility, req.VerifierAgentID)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProject(proj))
}

func (h *Handler) deleteProject(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	proj, err := h.domain.DeleteProject(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProject(proj))
}

func dereq(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// nameOrEmpty 把空串翻译成"不改"（service 侧 nil 才跳过）。
func nameOrEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func rowsToIssues(rows []sqlc.Issue) []issueView {
	items := make([]issueView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toIssue(x))
	}
	return items
}

func rowsToProjects(rows []sqlc.Project) []projectView {
	items := make([]projectView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toProject(x))
	}
	return items
}
