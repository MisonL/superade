package handler

// MISON-23（M5-H）：模型供应商 / 价目 / 成本核验的传输层。
//
// 按分工约定路由单独成文件，Register 末尾只挂一行；h.domain 为空不挂。
// 鉴权收口在 h.Require -> authz.Gate：读 = VerbRead（成员），写 = VerbModelConfig
// （owner/admin 且 actor=user，agent token 403 在 Gate 单点保证，服务层再 authorize
// 一次做纵深）。跨 workspace 的读写按不存在处理（服务层 ws 过滤，404 不泄露存在性）。
// 视图不含任何密钥字段：GET 响应只有 has_api_key + secret_id 引用。

import (
	"context"
	"net/http"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *Handler) registerModelCost(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	// 供应商 CRUD（写仅 owner/admin，SPEC-P1-03 §1 /model-providers）。
	mux.HandleFunc("GET /api/v1/model-providers", guard(authz.VerbRead, "model_provider", h.listModelProviders))
	mux.HandleFunc("POST /api/v1/model-providers", guard(authz.VerbModelConfig, "model_provider", h.createModelProvider))
	mux.HandleFunc("GET /api/v1/model-providers/{id}", guard(authz.VerbRead, "model_provider", h.getModelProvider))
	mux.HandleFunc("PUT /api/v1/model-providers/{id}", guard(authz.VerbModelConfig, "model_provider", h.updateModelProvider))
	mux.HandleFunc("DELETE /api/v1/model-providers/{id}", guard(authz.VerbModelConfig, "model_provider", h.deleteModelProvider))
	// 价目：只增（改价=新版本），读成员可用；无 PUT/DELETE 出口 = 历史价不可改写在路由层即成立
	// （GET /{id} 存在使误用方法得到 405 而不是 404，语义更准）。
	mux.HandleFunc("GET /api/v1/model-prices", guard(authz.VerbRead, "model_price", h.listModelPrices))
	mux.HandleFunc("GET /api/v1/model-prices/{id}", guard(authz.VerbRead, "model_price", h.getModelPrice))
	mux.HandleFunc("POST /api/v1/model-prices", guard(authz.VerbModelConfig, "model_price", h.createModelPrice))
	mux.HandleFunc("GET /api/v1/model-prices/effective", guard(authz.VerbRead, "model_price", h.effectiveModelPrice))
	// 成本核验结果（附表 run_cost_check 的对外口径；MISON-18 聚合消费同一列组）。
	mux.HandleFunc("GET /api/v1/runs/{id}/cost-check", guard(authz.VerbRead, "run", h.getRunCostCheck))
	mux.HandleFunc("POST /api/v1/runs/{id}/cost-check", guard(authz.VerbModelConfig, "run", h.verifyRunCost))
}

// ------------------------------------------------------------ views

type modelProviderView struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	BaseURL  string  `json:"base_url"`
	Enabled  bool    `json:"enabled"`
	SecretID *string `json:"secret_id,omitempty"`
	// HasAPIKey 只报告"存没存"，key 本体永不回显（验收：读接口无明文）。
	HasAPIKey bool   `json:"has_api_key"`
	CreatedAt string `json:"created_at"`
}

func toProviderView(p sqlc.ModelProvider) modelProviderView {
	return modelProviderView{
		ID: p.ID, Name: p.Name, Kind: p.Kind, BaseURL: p.BaseUrl, Enabled: p.Enabled,
		SecretID: p.SecretID, HasAPIKey: p.SecretID != nil && *p.SecretID != "",
		CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339),
	}
}

type modelPriceView struct {
	ID             string `json:"id"`
	Model          string `json:"model"`
	Version        int32  `json:"version"`
	PriceIn        int64  `json:"price_in_microusd_per_mtok"`
	PriceOut       int64  `json:"price_out_microusd_per_mtok"`
	PriceCacheRead *int64 `json:"price_cache_read_microusd_per_mtok,omitempty"`
	Currency       string `json:"currency"`
	EffectiveFrom  string `json:"effective_from"`
}

func toPriceView(p sqlc.ModelPrice) modelPriceView {
	return modelPriceView{
		ID: p.ID, Model: p.Model, Version: p.Version,
		PriceIn: p.PriceIn, PriceOut: p.PriceOut, PriceCacheRead: p.PriceCacheRead,
		Currency: p.Currency, EffectiveFrom: p.EffectiveFrom.UTC().Format(time.RFC3339),
	}
}

type costCheckView struct {
	RunID            string  `json:"run_id"`
	Status           string  `json:"status"`
	ReasonCode       string  `json:"reason_code"`
	Model            *string `json:"model,omitempty"`
	ProviderID       *string `json:"provider_id,omitempty"`
	PriceID          *string `json:"price_id,omitempty"`
	PriceVersion     *int32  `json:"price_version,omitempty"`
	CompletionTs     string  `json:"completion_ts"`
	ReportedMicrousd *int64  `json:"reported_microusd,omitempty"`
	RecostMicrousd   *int64  `json:"recost_microusd,omitempty"`
	DeltaMicrousd    *int64  `json:"delta_microusd,omitempty"`
	CheckedAt        string  `json:"checked_at"`
}

func toCostCheckView(c sqlc.RunCostCheck) costCheckView {
	return costCheckView{
		RunID: c.RunID, Status: c.Status, ReasonCode: c.ReasonCode,
		Model: c.Model, ProviderID: c.ProviderID, PriceID: c.PriceID, PriceVersion: c.PriceVersion,
		CompletionTs:     c.CompletionTs.UTC().Format(time.RFC3339),
		ReportedMicrousd: c.ReportedMicrousd, RecostMicrousd: c.RecostMicrousd, DeltaMicrousd: c.DeltaMicrousd,
		CheckedAt: c.CheckedAt.UTC().Format(time.RFC3339),
	}
}

// ------------------------------------------------------------ providers

func (h *Handler) listModelProviders(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListModelProviders(r.Context(), p.Subject())
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]modelProviderView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toProviderView(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) getModelProvider(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	row, err := h.domain.GetModelProvider(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProviderView(row))
}

type createProviderReq struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Enabled *bool  `json:"enabled"`
}

func (h *Handler) createModelProvider(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req createProviderReq
	if !h.decode(w, r, &req) {
		return
	}
	row, err := h.domain.CreateModelProvider(r.Context(), p.Subject(), service.CreateModelProviderInput{
		Name: req.Name, Kind: req.Kind, BaseURL: req.BaseURL, APIKey: req.APIKey, Enabled: req.Enabled,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toProviderView(row))
}

// updateProviderReq：kind 建后不可改（协议语义变了应新建，旧 run 归因才不会错位）。
type updateProviderReq struct {
	Name    *string `json:"name"`
	BaseURL *string `json:"base_url"`
	Enabled *bool   `json:"enabled"`
	APIKey  string  `json:"api_key"`
}

func (h *Handler) updateModelProvider(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req updateProviderReq
	if !h.decode(w, r, &req) {
		return
	}
	row, err := h.domain.UpdateModelProvider(r.Context(), p.Subject(), r.PathValue("id"),
		service.UpdateModelProviderInput{
			Name: req.Name, BaseURL: req.BaseURL, Enabled: req.Enabled, APIKey: req.APIKey,
		})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProviderView(row))
}

func (h *Handler) deleteModelProvider(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	if err := h.domain.DeleteModelProvider(r.Context(), p.Subject(), r.PathValue("id")); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ------------------------------------------------------------ prices

func (h *Handler) listModelPrices(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	rows, err := h.domain.ListModelPrices(r.Context(), p.Subject(), r.URL.Query().Get("model"),
		queryInt(r, "limit", 50))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]modelPriceView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toPriceView(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type createPriceReq struct {
	Model          string  `json:"model"`
	PriceIn        int64   `json:"price_in"`
	PriceOut       int64   `json:"price_out"`
	PriceCacheRead *int64  `json:"price_cache_read"`
	Currency       string  `json:"currency"`
	EffectiveFrom  *string `json:"effective_from"`
}

func (h *Handler) getModelPrice(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	row, err := h.domain.GetModelPriceByID(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toPriceView(row))
}

func (h *Handler) createModelPrice(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req createPriceReq
	if !h.decode(w, r, &req) {
		return
	}
	var eff *time.Time
	if req.EffectiveFrom != nil {
		t, terr := time.Parse(time.RFC3339, *req.EffectiveFrom)
		if terr != nil {
			h.mapDomainError(r.Context(), w,
				service.NewInvalid("invalid_effective_from", "effective_from 需为 RFC3339 时间"))
			return
		}
		eff = &t
	}
	row, err := h.domain.CreateModelPrice(r.Context(), p.Subject(), service.CreateModelPriceInput{
		Model: req.Model, PriceIn: req.PriceIn, PriceOut: req.PriceOut,
		PriceCacheRead: req.PriceCacheRead, Currency: req.Currency, EffectiveFrom: eff,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toPriceView(row))
}

func (h *Handler) effectiveModelPrice(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	model := r.URL.Query().Get("model")
	at := time.Time{}
	if v := r.URL.Query().Get("at"); v != "" {
		t, terr := time.Parse(time.RFC3339, v)
		if terr != nil {
			h.mapDomainError(r.Context(), w,
				service.NewInvalid("invalid_at", "at 需为 RFC3339 时间"))
			return
		}
		at = t
	} else {
		at = time.Now()
	}
	row, err := h.domain.EffectivePriceAt(r.Context(), p.Subject(), model, at)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toPriceView(row))
}

// ------------------------------------------------------------ cost check

func (h *Handler) getRunCostCheck(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	row, err := h.domain.GetRunCostCheck(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toCostCheckView(row))
}

func (h *Handler) verifyRunCost(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	row, err := h.domain.VerifyRunCost(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toCostCheckView(row))
}
