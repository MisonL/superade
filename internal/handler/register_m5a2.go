package handler

// MISON-29（M5-A2 收尾件）：私有项目 RBAC 的传输层补丁。
// dashboard/usage 的成员关系收窄在服务层（service/dashboard.go + 生成 SQL），
// PR 直读链沿 run→issue→project 的 404 口径已由 MISON-14 落地、测试钉死；
// 本文件只挂新路由：PATCH 角色变更别名，写路径复用 AddProjectMember 的
// upsert + 审计单点（见 service.UpdateProjectMemberRole）。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
)

func (h *Handler) registerM5A2(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("PATCH /api/v1/projects/{id}/members/{memberType}/{memberId}",
		guard(authz.VerbProjectMember, "project", h.updateProjectMemberRole))
}

type projectMemberRoleReq struct {
	Role string `json:"role"`
}

func (h *Handler) updateProjectMemberRole(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req projectMemberRoleReq
	if !h.decode(w, r, &req) {
		return
	}
	pm, err := h.domain.UpdateProjectMemberRole(r.Context(), sub, r.PathValue("id"),
		r.PathValue("memberType"), r.PathValue("memberId"), req.Role)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProjectMember(pm))
}
