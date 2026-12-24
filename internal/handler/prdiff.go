package handler

// PR diff 读取（MISON-12 Web"看 diff"）：投影 VCS MR changes；
// 未装配 diff 能力的 vcs 客户端显式报 capability_missing，不空报成功。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
)

func (h *Handler) prDiff(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	files, err := h.domain.PRDiff(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"files": files})
}
