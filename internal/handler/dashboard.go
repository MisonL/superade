package handler

// 看板三视图与成本聚合端点（MISON-12）。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
)

func (h *Handler) dashboardProgress(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	view, err := h.domain.Dashboard(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

func (h *Handler) usageAggregate(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.Usage(r.Context(), p.Subject(), queryStr(r, "group"), queryStr(r, "window"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": rows})
}
