package handler

// MISON-18（M5-C）：软性预算告警的传输层。
//
// 路由单独成文件（与 MISON-14/17/22 同一手法），只在 Register 末尾挂一行。
// 鉴权：GET 走通用 read（服务层再按私有项目收窄可见行）；PUT/DELETE 走
// authz.VerbBudgetManage（Gate 收口 owner/admin 且只放 user actor）。
// 预算是软性治理面：这里没有任何端点参与 run 门禁，超限只体现在台账与通知。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

func (h *Handler) registerBudget(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/budget", guard(authz.VerbRead, "budget", h.listBudgets))
	mux.HandleFunc("PUT /api/v1/budget", guard(authz.VerbBudgetManage, "budget", h.putBudget))
	mux.HandleFunc("DELETE /api/v1/budget/{id}", guard(authz.VerbBudgetManage, "budget", h.deleteBudget))
}

func (h *Handler) listBudgets(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListBudgets(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rows})
}

// putBudgetReq：limit_microusd 必填；period 缺省 monthly、warn_pct 缺省 80、
// enabled 缺省 true（见服务层归一化）。
type putBudgetReq struct {
	Scope         string `json:"scope"`
	ProjectID     string `json:"project_id"`
	Period        string `json:"period"`
	LimitMicrousd *int64 `json:"limit_microusd"`
	WarnPct       *int32 `json:"warn_pct"`
	Enabled       *bool  `json:"enabled"`
}

func (h *Handler) putBudget(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req putBudgetReq
	if !h.decode(w, r, &req) {
		return
	}
	// limit 用指针区分"没传"与"传了非法值"：没传也要报参数错，而不是拿 0 建一条
	// 永远超限的预算（服务层还会校验范围，越界显式 400）。
	var limit int64
	if req.LimitMicrousd != nil {
		limit = *req.LimitMicrousd
	}
	var warnPct int32
	if req.WarnPct != nil {
		warnPct = *req.WarnPct
	}
	view, err := h.domain.SetBudget(r.Context(), p.Subject(), service.BudgetInput{
		Scope: req.Scope, ProjectID: req.ProjectID, Period: req.Period,
		LimitMicrousd: limit, WarnPct: warnPct, Enabled: req.Enabled,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

func (h *Handler) deleteBudget(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	if err := h.domain.DeleteBudget(r.Context(), p.Subject(), r.PathValue("id")); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
