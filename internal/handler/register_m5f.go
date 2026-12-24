package handler

// MISON-19（M5-F）：DoR 模板 / 示例项目 / §6 指标汇总的传输层。
//
// 路由单独成文件（MISON-5 分工表钉死：新路由一律 register_*.go，routes.go 只挂一行）。
// 三个端点都只读为主 + 一条聚合写（sample），鉴权沿用既有动词：
//   - GET  /api/v1/templates/dor    VerbRead（成员可读；模板是产品预置文案，无对象级判断）
//   - POST /api/v1/projects/sample  VerbCreate "project"（与建项目同权限面）
//   - GET  /api/v1/metrics/summary  VerbRead "run"（与 dashboard/usage 同口径）
// 私有项目可见性收紧在服务层查询谓词内完成，handler 不做二次判定。

import (
	"context"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
)

func (h *Handler) registerM5F(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("GET /api/v1/templates/dor", guard(authz.VerbRead, "template", h.listDORTemplates))
	mux.HandleFunc("POST /api/v1/projects/sample", guard(authz.VerbCreate, "project", h.createSampleProject))
	mux.HandleFunc("GET /api/v1/metrics/summary", guard(authz.VerbRead, "run", h.metricsSummary))
}

// dorTemplateView 是模板对外形状；acceptance 与 issue.acceptance 列同格式（清单文本）。
type dorTemplateView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Acceptance  string `json:"acceptance"`
}

func (h *Handler) listDORTemplates(w http.ResponseWriter, _ *http.Request, _ context.Context, _ *identity.Principal) {
	tpls := service.DORTemplates()
	items := make([]dorTemplateView, 0, len(tpls))
	for _, t := range tpls {
		items = append(items, dorTemplateView{t.ID, t.Name, t.Description, t.Acceptance})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// createSampleProject 一键建示例项目 + 3 条带验收与意图示例的需求。
// 无请求体；响应沿用既有 project/issue 视图（与 POST /projects、POST /issues 同形）。
func (h *Handler) createSampleProject(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	res, err := h.domain.CreateSampleProject(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	issues := make([]map[string]any, 0, len(res.Issues))
	for _, si := range res.Issues {
		issues = append(issues, map[string]any{
			"template_id": si.TemplateID,
			"issue":       toIssue(si.Issue),
		})
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"project": toProject(res.Project),
		"issues":  issues,
	})
}

func (h *Handler) metricsSummary(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sum, err := h.domain.MetricsSummary(r.Context(), p.Subject(), queryStr(r, "window"), queryStr(r, "project_id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, sum)
}
