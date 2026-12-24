package handler

// MISON-32（M3-C）：外部身份待认领队列的传输层。
//
// 路由单独成文件（与 MISON-14/17/18/22/23 同一手法），Register 末尾只挂一行，
// h.domain 为空不挂。鉴权走 authz.VerbClaimRead/Bind/Dismiss（Gate 收口 user-only，
// "管理员或本人"分支在服务层收紧）；handler 不做二次权限判定。
// 对外投影刻意不含 payload：来件事件体属外部不可信内容，队列只透出身份键、
// 状态、认领留痕与来件摘要（SPEC-P1-03 §0(c) 的消费侧最小集）。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *Handler) registerClaims(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/pending-claims", guard(authz.VerbClaimRead, "pending_claim", h.listPendingClaims))
	mux.HandleFunc("POST /api/v1/pending-claims/{id}/claim", guard(authz.VerbClaimBind, "pending_claim", h.claimPending))
	mux.HandleFunc("POST /api/v1/pending-claims/{id}/dismiss", guard(authz.VerbClaimDismiss, "pending_claim", h.dismissPending))
}

// pendingClaimView 队列对外投影。inbound_count/first_seen/last_seen 仅列表给出
// （认领动作的响应回读单行，摘要由客户端刷新列表获取，不在写路径做聚合）。
type pendingClaimView struct {
	ID             string  `json:"id"`
	Provider       string  `json:"provider"`
	ExternalUserID string  `json:"external_user_id"`
	Status         string  `json:"status"`
	CreatedAt      *string `json:"created_at"`
	ClaimedBy      string  `json:"claimed_by,omitempty"`
	ClaimedAt      *string `json:"claimed_at,omitempty"`
	InboundCount   *int64  `json:"inbound_count,omitempty"`
	FirstSeenAt    *string `json:"first_seen_at,omitempty"`
	LastSeenAt     *string `json:"last_seen_at,omitempty"`
}

func claimViewFromListRow(r sqlc.ListPendingClaimsRow) pendingClaimView {
	count := r.InboundCount
	first, last := ts(r.FirstSeen), ts(r.LastSeen)
	return pendingClaimView{
		ID: r.ID, Provider: r.Provider, ExternalUserID: r.ExternalUserID, Status: r.Status,
		CreatedAt: ts(r.CreatedAt), ClaimedBy: nz(r.ClaimedBy), ClaimedAt: tsp(r.ClaimedAt),
		InboundCount: &count, FirstSeenAt: first, LastSeenAt: last,
	}
}

func claimViewFromClaim(p sqlc.PendingClaim) pendingClaimView {
	return pendingClaimView{
		ID: p.ID, Provider: p.Provider, ExternalUserID: p.ExternalUserID, Status: p.Status,
		CreatedAt: ts(p.CreatedAt), ClaimedBy: nz(p.ClaimedBy), ClaimedAt: tsp(p.ClaimedAt),
	}
}

func (h *Handler) listPendingClaims(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListPendingClaims(r.Context(), p.Subject(),
		queryStr(r, "provider"), queryStr(r, "status"),
		queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]pendingClaimView, 0, len(rows))
	for _, row := range rows {
		items = append(items, claimViewFromListRow(row))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type claimBindReq struct {
	UserID string `json:"user_id"`
	Reason string `json:"reason"`
}

func (h *Handler) claimPending(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var in claimBindReq
	if !h.decode(w, r, &in) {
		return
	}
	claim, ident, err := h.domain.ClaimPending(r.Context(), p.Subject(), service.ClaimPendingInput{
		ClaimID: r.PathValue("id"), TargetUserID: in.UserID, Reason: in.Reason,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "claim": claimViewFromClaim(claim), "bound_user_id": nz(ident.UserID),
	})
}

type claimDismissReq struct {
	Reason string `json:"reason"`
}

func (h *Handler) dismissPending(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var in claimDismissReq
	if !h.decode(w, r, &in) {
		return
	}
	claim, err := h.domain.DismissPending(r.Context(), p.Subject(), r.PathValue("id"), in.Reason)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "claim": claimViewFromClaim(claim)})
}
