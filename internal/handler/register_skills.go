package handler

// MISON-33（M3-D）：Skills 最简集的传输层。
//
// 路由单独成文件（与 register_issue_context.go 同一手法）：routes.go 只在 Register
// 末尾挂一行，内部自守卫 h.domain nil。鉴权全部复用 h.Require -> authz.Gate 单点，
// 沿用既有 verb（read/create/update/delete），不新增绕过入口；private 的
// "仅创建者/空间管理员"收紧在服务层做，不在这里另写一套权限判定。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

func (h *Handler) registerSkills(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/skills", guard(authz.VerbRead, "skill", h.listSkills))
	mux.HandleFunc("POST /api/v1/skills", guard(authz.VerbCreate, "skill", h.createSkill))
	mux.HandleFunc("GET /api/v1/skills/{id}", guard(authz.VerbRead, "skill", h.getSkill))
	mux.HandleFunc("PATCH /api/v1/skills/{id}", guard(authz.VerbUpdate, "skill", h.patchSkill))
	mux.HandleFunc("DELETE /api/v1/skills/{id}", guard(authz.VerbDelete, "skill", h.deleteSkill))
	mux.HandleFunc("GET /api/v1/agents/{id}/skills", guard(authz.VerbRead, "agent_skill_binding", h.getAgentSkills))
	// MISON-46：绑定写面走 skill.bind_manage（user-only + owner/admin）。整组替换语义下
	// PUT 一次就同时完成"改绑"和"擦掉原有绑定"，所以没有另开 DELETE 路由；空数组即全解绑，
	// 与改绑同口令。读面保持成员可读（Web 展示与诊断要用，视图不含正文）。
	mux.HandleFunc("PUT /api/v1/agents/{id}/skills", guard(authz.VerbSkillBind, "agent_skill_binding", h.putAgentSkills))
}

type skillResp struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Description   string  `json:"description"`
	Visibility    string  `json:"visibility"`
	Revision      int32   `json:"revision"`
	CreatedByType *string `json:"created_by_type,omitempty"`
	CreatedBy     *string `json:"created_by,omitempty"`
	CreatedAt     *string `json:"created_at,omitempty"`
	UpdatedAt     *string `json:"updated_at,omitempty"`
	// Content 只在单条读取（GET /skills/{id}、PATCH 回显）出现；列表不带正文。
	Content string `json:"content,omitempty"`
	CanEdit bool   `json:"can_edit"`
	Deleted bool   `json:"deleted,omitempty"`
}

func toSkillResp(v service.SkillView) skillResp {
	out := skillResp{
		ID: v.Row.ID, Name: v.Row.Name, Description: v.Row.Description,
		Visibility: v.Row.Visibility, Revision: v.Row.Revision,
		CreatedByType: v.Row.CreatedByType, CreatedBy: v.Row.CreatedBy,
		CreatedAt: tsp(&v.Row.CreatedAt), UpdatedAt: tsp(&v.Row.UpdatedAt),
		CanEdit: v.CanManage,
	}
	if v.ContentIncluded {
		out.Content = v.Row.Content
	}
	if v.Row.DeletedAt != nil {
		out.Deleted = true
	}
	return out
}

func (h *Handler) listSkills(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListSkills(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]skillResp, 0, len(rows))
	for _, v := range rows {
		items = append(items, toSkillResp(v))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) createSkill(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Content     string `json:"content"`
		Visibility  string `json:"visibility"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	v, err := h.domain.CreateSkill(r.Context(), p.Subject(), service.CreateSkillInput{
		Name: req.Name, Description: req.Description, Content: req.Content, Visibility: req.Visibility,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toSkillResp(v))
}

func (h *Handler) getSkill(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	v, err := h.domain.GetSkill(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toSkillResp(v))
}

func (h *Handler) patchSkill(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	// 指针字段 = 只改提交的列（空串是合法的"清空"，与缺省区分）。
	var req struct {
		Description *string `json:"description"`
		Content     *string `json:"content"`
		Visibility  *string `json:"visibility"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	v, err := h.domain.PatchSkill(r.Context(), p.Subject(), r.PathValue("id"), service.PatchSkillInput{
		Description: req.Description, Content: req.Content, Visibility: req.Visibility,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toSkillResp(v))
}

func (h *Handler) deleteSkill(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	v, err := h.domain.DeleteSkill(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toSkillResp(v))
}

func (h *Handler) getAgentSkills(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListAgentSkills(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rows})
}

func (h *Handler) putAgentSkills(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req struct {
		// 必填且允许为空数组（空数组 = 全解绑）；缺省/未传与"忘记传字段"要能区分，
		// 所以用指针 + 显式判 nil。
		SkillIDs *[]string `json:"skill_ids"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	if req.SkillIDs == nil {
		httpx.WriteError(w, http.StatusBadRequest, "skill_ids_required",
			"整组替换必须显式传 skill_ids（清空传空数组）", nil)
		return
	}
	if err := h.domain.SetAgentSkills(r.Context(), p.Subject(), r.PathValue("id"), *req.SkillIDs); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
