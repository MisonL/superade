package handler

// MISON-27（M5-J）：run 回放时间线端点的传输层。
//
// 路由单独成文件（与 MISON-14/17/22 同一手法）：routes.go 是并行 issue 的热点，
// 这里只在 Register 末尾挂一行 `h.registerReplay(mux)`，且 h.domain 为空时不挂。
// GET /runs/{id}/replay 是 transcript 的结构化升级：两条 seq 流（daemon/server）
// 按流内序归并成单一时间线，并入事件脊柱、评审决策与 issue_context 的问答/返工
// 标记；逐段 usage、累计成本、逐 attempt 汇总与失败定位（可跳转锚点）。
// transcript 端点保持原分页契约不动（含本次新增的 src 字段——纯增量，老客户端
// 忽略即可）。搜索的 q= 参数挂在 listIssues / listComments 既有端点上，见
// issue.go 与 service 层 searchArgs。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
)

func (h *Handler) registerReplay(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/runs/{id}/replay", guard(authz.VerbRead, "run", h.runReplay))
}

func (h *Handler) runReplay(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	res, err := h.domain.RunReplay(r.Context(), sub, r.PathValue("id"), queryInt(r, "limit", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}
