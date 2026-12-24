package handler

// MISON-35（M3-E）：飞书集成配置与连通性自检的传输层。
//
// 路由单独成文件（register_*.go 惯例），Register 末尾挂一行，h.domain 为空不挂。
// 鉴权 authz.VerbIntegrationManage（user-only + owner/admin，见 gate）。
// 注意与入站回调白名单的关系：/api/v1/integrations/ 的默认拒绝子树（registerInbound）
// 只在无更精确路由时兜底，这里三条精确路由优先命中，其余组合仍被拒。
// GET/PUT 响应绝不含 app_secret——service 视图里根本没有该字段。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

func (h *Handler) registerFeishuIn(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(fn Guarded) http.HandlerFunc {
		return h.Require(authz.VerbIntegrationManage, "integration", "", fn)
	}
	mux.HandleFunc("GET /api/v1/integrations/feishu", guard(h.getFeishuIntegration))
	mux.HandleFunc("PUT /api/v1/integrations/feishu", guard(h.putFeishuIntegration))
	mux.HandleFunc("POST /api/v1/integrations/feishu/verify", guard(h.verifyFeishuIntegration))
}

func (h *Handler) getFeishuIntegration(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	view, err := h.domain.GetFeishuIntegration(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

type feishuConfigReq struct {
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
	Bindings  []struct {
		ChatID    string `json:"chat_id"`
		ProjectID string `json:"project_id"`
	} `json:"chat_bindings"`
	EventKinds []string `json:"event_kinds"`
}

func (h *Handler) putFeishuIntegration(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var in feishuConfigReq
	if !h.decode(w, r, &in) {
		return
	}
	bindings := make([]service.FeishuBindingInput, 0, len(in.Bindings))
	for _, b := range in.Bindings {
		bindings = append(bindings, service.FeishuBindingInput{ChatID: b.ChatID, ProjectID: b.ProjectID})
	}
	view, err := h.domain.PutFeishuIntegration(r.Context(), p.Subject(), service.FeishuConfigInput{
		AppID: in.AppID, AppSecret: in.AppSecret, ChatBindings: bindings, EventKinds: in.EventKinds,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

func (h *Handler) verifyFeishuIntegration(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	out, err := h.domain.VerifyFeishuIntegration(r.Context(), p.Subject())
	if err != nil {
		// 失败详情（reason）已脱敏且在 err details 内，走统一错误信封透出。
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
