package handler

// MISON-17（M5-B）：事件驱动站内通知与 Web 收件箱的传输层。
//
// 路由单独成文件（与 MISON-14/22 同一手法）：routes.go 是并行 issue 撞过的热点，
// 这里只在 Register 末尾挂一行，且 h.domain 为空时不挂。
// 鉴权走 authz.VerbInboxRead/Write（actorsFor 只放 user：agent token 全部 403）；
// 收件箱按 (workspace_id, user_id) 双限定在服务层收口（ADR-014），handler 不做二次判定。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *Handler) registerNotifications(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/notifications", guard(authz.VerbInboxRead, "notification", h.listInbox))
	mux.HandleFunc("GET /api/v1/notifications/summary", guard(authz.VerbInboxRead, "notification", h.inboxSummary))
	mux.HandleFunc("POST /api/v1/notifications/read-all", guard(authz.VerbInboxWrite, "notification", h.readAllInbox))
	mux.HandleFunc("POST /api/v1/notifications/{id}/read", guard(authz.VerbInboxWrite, "notification", h.readOneInbox))
	mux.HandleFunc("GET /api/v1/notifications/prefs", guard(authz.VerbInboxRead, "notification", h.listNotifyPrefs))
	mux.HandleFunc("PUT /api/v1/notifications/prefs", guard(authz.VerbInboxWrite, "notification", h.putNotifyPref))
}

// notificationView：ref 原样透出（{issue_id, issue_number, issue_title, run_id, reason}），
// Web 端据此跳 /issues/{id} 与 /runs/{id}，列表渲染不需要再回查业务表。
type notificationView struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Read      bool            `json:"read"`
	Ref       json.RawMessage `json:"ref"`
	CreatedAt *string         `json:"created_at,omitempty"`
}

func toNotification(n sqlc.Notification) notificationView {
	return notificationView{
		ID: n.ID, Kind: n.Kind, Read: n.Read,
		Ref: json.RawMessage(n.Ref), CreatedAt: ts(n.CreatedAt),
	}
}

func (h *Handler) listInbox(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var unread *bool
	if v := strings.ToLower(queryStr(r, "unread")); v != "" {
		switch v {
		case "true", "1", "yes":
			t := true
			unread = &t
		case "false", "0", "no":
			// "false" 与不传同义（列全部）：收件箱没有"只看已读"的语义，
			// 把 false 解释成已读过滤只会得到让人困惑的空列表。
		default:
			httpx.WriteError(w, http.StatusBadRequest, "invalid_unread", "unread 只能是 true|false", nil)
			return
		}
	}
	rows, count, err := h.domain.ListInbox(r.Context(), p.Subject(), unread,
		queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]notificationView, 0, len(rows))
	for _, n := range rows {
		items = append(items, toNotification(n))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "unread_count": count})
}

// inboxSummary 是顶栏角标的轻量轮询（只回未读数，不拉列表）。
func (h *Handler) inboxSummary(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	n, err := h.domain.UnreadInboxCount(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"unread_count": n})
}

func (h *Handler) readOneInbox(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	if err := h.domain.MarkInboxRead(r.Context(), p.Subject(), r.PathValue("id")); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) readAllInbox(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	updated, err := h.domain.MarkAllInboxRead(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": updated})
}

type notifyPrefView struct {
	Channel string `json:"channel"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
}

func (h *Handler) listNotifyPrefs(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListNotifyPrefs(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	prefs := make([]notifyPrefView, 0, len(rows))
	for _, x := range rows {
		prefs = append(prefs, notifyPrefView{Channel: x.Channel, Kind: x.Kind, Enabled: x.Enabled})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"prefs": prefs})
}

type putNotifyPrefReq struct {
	Channel string `json:"channel"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
}

func (h *Handler) putNotifyPref(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var in putNotifyPrefReq
	if !h.decode(w, r, &in) {
		return
	}
	row, err := h.domain.SetNotifyPref(r.Context(), p.Subject(), service.NotifyPrefInput{
		Channel: in.Channel, Kind: in.Kind, Enabled: in.Enabled,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, notifyPrefView{Channel: row.Channel, Kind: row.Kind, Enabled: row.Enabled})
}
