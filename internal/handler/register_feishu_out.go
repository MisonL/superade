package handler

// MISON-36（M3-F）：飞书出站的传输层。
//
//   - POST /api/v1/integrations/feishu/test-message（集成页「发送测试消息」）：
//     鉴权同集成配置（integration.manage，仅 owner/admin 真人）；同步外呼当场给
//     成败，失败细节走统一错误信封的 details.reason（已脱敏，绝不含密钥/token）。
//   - GET /api/v1/notifications/channels：通知设置页的渠道可用性视图
//     （feishu 渠道的接通态与本人映射态可见；email 诚实报未接通）。
//
// 路由单独成文件（register_*.go 惯例），Register 末尾挂一行，h.domain 为空不挂。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
)

func (h *Handler) registerFeishuOut(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(fn Guarded) http.HandlerFunc {
		return h.Require(authz.VerbIntegrationManage, "integration", "", fn)
	}
	mux.HandleFunc("POST /api/v1/integrations/feishu/test-message", guard(h.sendFeishuTest))
	mux.HandleFunc("GET /api/v1/notifications/channels",
		h.Require(authz.VerbInboxRead, "notification", "", h.notifyChannels))
}

func (h *Handler) sendFeishuTest(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	out, err := h.domain.SendFeishuTestMessage(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) notifyChannels(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ChannelsStatus(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"channels": rows})
}
