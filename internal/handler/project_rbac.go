package handler

// MISON-14（M5-A）：私有项目 RBAC 的传输层。路由全部复用 h.Require -> authz.Gate
// 单点（成员/仓库管理动词仅 workspace owner/admin 过门），对象级收紧与
// 审计在同名 service 方法内完成；不可见一律 404，不泄露存在性。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *Handler) registerProjectRBAC(mux *http.ServeMux) {
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/projects/{id}/members", guard(authz.VerbRead, "project_member", h.listProjectMembers))
	mux.HandleFunc("POST /api/v1/projects/{id}/members", guard(authz.VerbProjectMember, "project", h.addProjectMember))
	mux.HandleFunc("DELETE /api/v1/projects/{id}/members/{memberType}/{memberId}",
		guard(authz.VerbProjectMember, "project", h.removeProjectMember))
	mux.HandleFunc("GET /api/v1/projects/{id}/repos", guard(authz.VerbRead, "project_repo", h.listProjectRepos))
	mux.HandleFunc("POST /api/v1/projects/{id}/repos", guard(authz.VerbProjectRepo, "project", h.bindProjectRepo))
	mux.HandleFunc("DELETE /api/v1/projects/{id}/repos/{repoId}", guard(authz.VerbProjectRepo, "project", h.unbindProjectRepo))
}

type projectMemberView struct {
	MemberType string `json:"member_type"`
	MemberID   string `json:"member_id"`
	Role       string `json:"role"`
}

type projectMemberReq struct {
	MemberType string `json:"member_type"`
	MemberID   string `json:"member_id"`
	Role       string `json:"role"`
}

func (h *Handler) listProjectMembers(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListProjectMembers(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]projectMemberView, 0, len(rows))
	for _, m := range rows {
		items = append(items, toProjectMember(m))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) addProjectMember(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req projectMemberReq
	if !h.decode(w, r, &req) {
		return
	}
	pm, created, err := h.domain.AddProjectMember(r.Context(), sub, r.PathValue("id"),
		req.MemberType, req.MemberID, req.Role)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	status := http.StatusOK // 角色更新/幂等重放
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, toProjectMember(pm))
}

func (h *Handler) removeProjectMember(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	removed, err := h.domain.RemoveProjectMember(r.Context(), sub, r.PathValue("id"),
		r.PathValue("memberType"), r.PathValue("memberId"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"removed": removed})
}

func (h *Handler) listProjectRepos(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListProjectRepos(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]projectRepoView, 0, len(rows))
	for _, rp := range rows {
		items = append(items, toProjectRepo(rp))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type bindRepoReq struct {
	RepoID string `json:"repo_id"`
}

func (h *Handler) bindProjectRepo(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req bindRepoReq
	if !h.decode(w, r, &req) {
		return
	}
	created, err := h.domain.BindProjectRepo(r.Context(), sub, r.PathValue("id"), req.RepoID)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	status := http.StatusOK // 幂等：重复绑定返回 200
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, map[string]any{"project_id": r.PathValue("id"), "repo_id": req.RepoID, "bound": true})
}

func (h *Handler) unbindProjectRepo(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	unbound, err := h.domain.UnbindProjectRepo(r.Context(), sub, r.PathValue("id"), r.PathValue("repoId"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"unbound": unbound})
}

func toProjectMember(m sqlc.ProjectMember) projectMemberView {
	return projectMemberView{MemberType: m.MemberType, MemberID: m.MemberID, Role: m.Role}
}

type projectRepoView struct {
	ID            string  `json:"id"`
	HostKind      string  `json:"host_kind"`
	ExternalID    string  `json:"external_id"`
	CloneURL      string  `json:"clone_url"`
	DefaultBranch string  `json:"default_branch"`
	CreatedAt     *string `json:"created_at,omitempty"`
}

func toProjectRepo(r sqlc.Repo) projectRepoView {
	return projectRepoView{
		ID: r.ID, HostKind: r.HostKind, ExternalID: r.ExternalID,
		CloneURL: r.CloneUrl, DefaultBranch: r.DefaultBranch, CreatedAt: ts(r.CreatedAt),
	}
}
