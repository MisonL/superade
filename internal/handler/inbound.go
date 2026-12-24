package handler

// 入站回调路由（MISON-12 / SPEC-P1-03 §0）：
// 白名单只有机器入站两类 —— POST /api/v1/integrations/{provider}/events 与
// POST /api/v1/repos/{id}/webhook；其余 /api/v1/integrations/、/api/v1/repos/
// 下的未登记组合一律默认拒绝（catch-all 子树只在无精确路由命中时生效）。
// 机器回调不带 JWT：凭据 = HMAC 密钥（verify 落库），三要件在 service 层强制。

import (
	"io"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/service"
)

// inboundBodyLimit 是回调请求体上限（1 MiB，够 CI/MR 事件，挡大包）。
const inboundBodyLimit = 1 << 20

func (h *Handler) registerInbound(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	mux.HandleFunc("POST /api/v1/integrations/{provider}/events", h.rateInbound(h.integrationEvents))
	mux.HandleFunc("POST /api/v1/repos/{id}/webhook", h.rateInbound(h.repoWebhook))

	deny := func(w http.ResponseWriter, r *http.Request) {
		h.logPrintf("inbound default-deny: %s %s from %s", r.Method, r.URL.Path, httpx.ClientIP(r))
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden,
			"入站路径不在白名单：仅 /integrations/{provider}/events 与 /repos/{id}/webhook|verify", nil)
	}
	mux.HandleFunc("/api/v1/integrations/", deny)
	mux.HandleFunc("/api/v1/repos/", deny)
}

// rateInbound 给机器回调单独一组限流（防刷链；比 auth 宽但必须有界）。
func (h *Handler) rateInbound(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.inboundLimiter != nil && !h.inboundLimiter.Allow(httpx.ClientIP(r)+"|"+r.URL.Path) {
			httpx.WriteError(w, http.StatusTooManyRequests, httpx.CodeRateLimited, "inbound rate limit exceeded", nil)
			return
		}
		next(w, r)
	}
}

func (h *Handler) repoWebhook(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readInboundBody(w, r)
	if !ok {
		return
	}
	verdict, err := h.domain.HandleRepoWebhook(r.Context(), r.PathValue("id"), r.Header, body)
	h.replyInbound(w, verdict, err)
}

func (h *Handler) integrationEvents(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readInboundBody(w, r)
	if !ok {
		return
	}
	verdict, err := h.domain.HandleIntegrationEvent(r.Context(), r.PathValue("provider"), r.Header, body)
	h.replyInbound(w, verdict, err)
}

func (h *Handler) readInboundBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, inboundBodyLimit+1))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "read_body", "读取请求体失败", nil)
		return nil, false
	}
	if len(raw) > inboundBodyLimit {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large", "回调体超过 1MiB 上限", nil)
		return nil, false
	}
	return raw, true
}

func (h *Handler) replyInbound(w http.ResponseWriter, verdict service.InboundVerdict, err error) {
	if err != nil {
		h.mapDomainError(w, err)
		return
	}
	httpx.WriteJSON(w, verdict.Status, verdict.Body)
}
