package handler

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

// MISON-11（M4-E）的 REST 端点：
//   POST /api/v1/runs/{id}/pr           登记 PR（证据核验的 tip 来源 + 合并门对象）
//   GET  /api/v1/runs/{id}/prs          列某 run 的 PR
//   GET  /api/v1/prs/{id}               读一条 PR
//   POST /api/v1/prs/{id}/merge         PR 合并门（ADR-019 分级：authz.VerbMerge 对 user/agent
//                                       开矩阵口，agent 自合还须过服务层的实现方本人 +
//                                       证据可信源 + 验收门三条，缺一条即 403/409）
//   GET  /api/v1/workspace-units        列任务空间（每 run 的独立 worktree）
//   GET  /api/v1/workspace-units/{id}   读一个任务空间
//
// 字段形状沿用 SPEC-P1-03 §1：写幂等、错误体 {error:{code,message,details}}、
// 成功体 {data:...}；鉴权/作用域复用 h.Require（不另建一套中间件）。

type prCreateReq struct {
	URL      string `json:"url"`
	HeadSHA  string `json:"head_sha"`
	BaseSHA  string `json:"base_sha"`
	Number   *int64 `json:"number"`
	RepoID   string `json:"repo_id"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`
	RepoKind string `json:"host_kind"`
}

func (h *Handler) registerPR(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req prCreateReq
	if !h.decode(w, r, &req) {
		return
	}
	pr, replayed, err := h.domain.RegisterPR(r.Context(), sub, r.PathValue("id"), service.PRInput{
		URL: req.URL, HeadSHA: req.HeadSHA, BaseSHA: req.BaseSHA, Number: req.Number,
		RepoID: req.RepoID, Title: req.Title, Reason: req.Reason, RepoKind: req.RepoKind,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, toPR(pr))
}

func (h *Handler) listRunPRs(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListPRsByRun(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]prView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toPR(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) getPR(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	pr, err := h.domain.GetPR(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toPR(pr))
}

type prMergeReq struct {
	ExpectedHeadSHA string `json:"expected_head_sha"`
	Reason          string `json:"reason"`
}

func (h *Handler) mergePR(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req prMergeReq
	if r.ContentLength > 0 {
		if !h.decode(w, r, &req) {
			return
		}
	}
	pr, run, err := h.domain.MergePR(r.Context(), sub, r.PathValue("id"), service.MergePRInput{
		ExpectedHeadSHA: req.ExpectedHeadSHA, Reason: req.Reason,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"pr":  toPR(pr),
		"run": h.runView(r.Context(), sub, run),
	})
}

func (h *Handler) listWorkspaceUnits(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListWorkspaceUnits(r.Context(), sub, service.ListWorkspaceUnitsInput{
		RunID: queryStr(r, "run_id"), Limit: queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]unitView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toUnit(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) getWorkspaceUnit(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	u, err := h.domain.GetWorkspaceUnit(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toUnit(u))
}

// syncPR 处理 POST /api/v1/prs/{id}/sync（MISON-43 状态回流的手动刷新口）。
// 每次调用都向托管平台读回 tip/状态/流水线并落快照——为了不让"刷新"变成 VCS
// 读风暴，这里按 PR 限流（10/s 桶、20 突发）；入站事件泵走的队列路径不受此限。
func (h *Handler) syncPR(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	key := "pr-sync|" + r.PathValue("id")
	if h.syncLimiter != nil && !h.syncLimiter.Allow(key) {
		httpx.WriteError(w, http.StatusTooManyRequests, httpx.CodeRateLimited,
			"PR 读回过于频繁，稍后重试（事件泵会自动回流最新状态）", nil)
		return
	}
	res, err := h.domain.SyncPRStatus(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"pr":      toPR(res.PR),
		"changed": res.Changed,
		"note":    res.Note,
	})
}
