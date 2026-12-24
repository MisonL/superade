package service

// MISON-23（M5-H）· SPEC-P1-01 §4 Must#4、SPEC-P1-03 §1（/model-providers CRUD、/secrets）：
// BYO 模型供应商与价目的服务层。要点：
//   - 写面仅 workspace owner/admin 的人类身份（authz.VerbModelConfig：roles owner/admin、
//     actors user）；agent token 改价 403 是硬验收。读面成员可用（Web 展示成本口径）。
//   - API key 只写入 secret 表（scope='model'，信封加密，复用 MISON-12 的 EnvelopeSecrets）；
//     任何读接口、审计 payload、日志都不出现明文——响应视图根本没有 key 字段，
//     轮换走 Rotate 原地覆盖密文。
//   - base_url 走域名 allowlist + 内网/元数据地址拒绝（SSRF 的配置面防线；运行期出网
//     由 per-run allowlist 独立强制，这里不放松）。
//   - 价目只增不改不删：改价 = 新 version + effective_from，服务层不提供任何
//     UPDATE/DELETE 价目的出口，历史价永远可复算。

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// isNoRows 把 pgx 的"没查到"与真错误分开（本文件与 costcheck 共用）。
func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// modelProviderKinds 与 0001 的 CHECK 枚举一致（openai_compat|anthropic_compat|custom）。
var modelProviderKinds = map[string]bool{"openai_compat": true, "anthropic_compat": true, "custom": true}

// defaultModelProviderHosts 是内置 BYO 端点白名单（锁定决策 DeepSeek/Qwen 起步，
// 兼容主流开放协议端点）。自托管/内网端点由部署方经 SUPERADE_MODEL_PROVIDER_HOSTS
// 显式加白；即便加白了内网域名，私有 IP 字面量与元数据地址仍会被拒绝（纵深两层）。
var defaultModelProviderHosts = []string{
	"api.deepseek.com",
	"dashscope.aliyuncs.com",
	"api.moonshot.cn",
	"open.bigmodel.cn",
	"ark.cn-beijing.volces.com",
	"api.minimaxi.com",
	"api.siliconflow.cn",
	"api.openai.com",
	"api.anthropic.com",
}

func (s *Service) modelHostAllowlist() []string {
	if len(s.modelHosts) > 0 {
		return s.modelHosts
	}
	return defaultModelProviderHosts
}

// ValidateProviderBaseURL 校验供应商端点并返回规范化 URL（scheme://host[:port][/path]）。
// 拒绝链（错误 details 带 reason_code，便于前端指到具体一条）：
// https-only → 禁 userinfo/query/fragment → host 非空 →
// IP 字面量必须全球单播且非 loopback/私有/链路本地（169.254.169.254 即在此拒）/组播/保留——
// IP 字面量的私有段在任何 allowlist 配置下都直接拒绝，这是「内网/元数据地址拒绝」的硬底线；
// 域名先过 allowlist（精确或子域），未加白时再按内部名（localhost/.local/.internal/.lan、
// 单标签）给出更具体的拒绝码——加白后的自托管内网名是部署方的显式意图，允许通过。
// 导出给测试与 handler 复用（同一套判定，不在传输层再写一遍）。
func ValidateProviderBaseURL(raw string, allowlist []string) (string, string) {
	// 返回 (normalized, reason_code)；reason_code 空串 = 通过。
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "base_url_empty"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "base_url_unparsable"
	}
	if u.Scheme != "https" {
		return "", "scheme_not_https"
	}
	if u.User != nil {
		return "", "userinfo_forbidden"
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "query_fragment_forbidden"
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", "host_empty"
	}
	if ip, perr := netip.ParseAddr(host); perr == nil {
		if !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsPrivate() ||
			ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
			ip.IsUnspecified() {
			return "", "internal_address_rejected"
		}
		host = ip.String() // 规范化（去前导零、压缩）
	} else {
		if hostAllowed(host, allowlist) {
			// 显式加白（含自托管内网名）→ 通过。
		} else if isInternalName(host) {
			return "", "internal_name_rejected"
		} else if !strings.Contains(host, ".") {
			return "", "host_not_qualified"
		} else {
			return "", "host_not_allowlisted"
		}
	}
	out := "https://" + host
	if u.Port() != "" {
		out += ":" + u.Port()
	}
	if pth := strings.TrimRight(u.Path, "/"); pth != "" {
		out += pth
	}
	return out, ""
}

func isInternalName(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan")
}

func hostAllowed(host string, allowlist []string) bool {
	for _, e := range allowlist {
		e = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(e, ".")))
		if e == "" {
			continue
		}
		if host == e || strings.HasSuffix(host, "."+e) {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------- provider CRUD

// CreateModelProviderInput 里 APIKey 是明文进、密文存：函数返回前不落任何
// 包含它的字段，视图层没有 key 出口。
type CreateModelProviderInput struct {
	Name    string
	Kind    string
	BaseURL string
	APIKey  string
	Enabled *bool
}

// UpdateModelProviderInput 指针字段 = 未提供则不动；kind 建后不可改
// （协议语义变化应新建供应商，避免旧 run 归因错位）。APIKey 非空 = 轮换。
type UpdateModelProviderInput struct {
	Name    *string
	BaseURL *string
	Enabled *bool
	APIKey  string
}

func (s *Service) requireModelAdmin(ctx context.Context, sub authz.Subject) (string, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return "", err
	}
	if err := s.authorize(ctx, sub, authz.VerbModelConfig, "model_provider", ""); err != nil {
		return "", err
	}
	return wsID, nil
}

// CreateModelProvider 落供应商行；重名 409，base_url 不过校验 400。
func (s *Service) CreateModelProvider(ctx context.Context, sub authz.Subject, in CreateModelProviderInput) (sqlc.ModelProvider, error) {
	wsID, err := s.requireModelAdmin(ctx, sub)
	if err != nil {
		return sqlc.ModelProvider{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		return sqlc.ModelProvider{}, errInvalid("invalid_name", "供应商名必填且不超过 64 字符")
	}
	kind := strings.TrimSpace(in.Kind)
	if !modelProviderKinds[kind] {
		return sqlc.ModelProvider{}, errInvalid("invalid_kind", "kind 只能是 openai_compat|anthropic_compat|custom")
	}
	base, reason := ValidateProviderBaseURL(in.BaseURL, s.modelHostAllowlist())
	if reason != "" {
		return sqlc.ModelProvider{}, errInvalid("invalid_base_url", "base_url 被拒绝: "+reason).
			withDetails("reason_code", reason)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	pid := ids.New()
	var out sqlc.ModelProvider
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		var secretID *string
		if key := strings.TrimSpace(in.APIKey); key != "" {
			if s.secrets == nil {
				return newError(httpStatusInternal, "secrets_not_configured", "密钥信封未装配，无法保存 API key")
			}
			sid, serr := s.secrets.SealScoped(ctx, q, wsID, modelSecretName(pid), []byte(key), "model")
			if serr != nil {
				return newError(httpStatusInternal, "seal_model_key", "API key 加密落库失败")
			}
			secretID = &sid
		}
		p, err := q.CreateModelProvider(ctx, sqlc.CreateModelProviderParams{
			ID: pid, WorkspaceID: wsID, Name: name, Kind: kind, BaseUrl: base,
			SecretID: secretID, Enabled: enabled,
		})
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("provider_name_taken", "同名供应商已存在")
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_provider_field", "供应商字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "create_model_provider", err.Error())
		}
		// 审计 payload 只带引用与口径字段，绝不带 key。
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "model_provider.create", "model_provider", p.ID, "", "",
			map[string]any{"name": p.Name, "kind": p.Kind, "base_url": p.BaseUrl,
				"has_api_key": secretID != nil, "secret_id": nzStr(secretID)}); aerr != nil {
			return aerr
		}
		out = p
		return nil
	})
	return out, err
}

// modelSecretName 是供应商密钥在 secret 表的稳定行名（轮换原地覆盖，删除随行回收）。
func modelSecretName(providerID string) string { return "model-provider:" + providerID }

func nzStr(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (s *Service) GetModelProvider(ctx context.Context, sub authz.Subject, id string) (sqlc.ModelProvider, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.ModelProvider{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "model_provider", id); err != nil {
		return sqlc.ModelProvider{}, err
	}
	p, err := s.q().GetModelProvider(ctx, sqlc.GetModelProviderParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if isNoRows(err) {
			// 跨 workspace 与不存在同口径（404 不泄露存在性，与 MISON-14/22 一致）。
			return sqlc.ModelProvider{}, errNotFound("model_provider", id)
		}
		return sqlc.ModelProvider{}, newError(httpStatusInternal, "get_model_provider", err.Error())
	}
	return p, nil
}

func (s *Service) ListModelProviders(ctx context.Context, sub authz.Subject) ([]sqlc.ModelProvider, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "model_provider", ""); err != nil {
		return nil, err
	}
	rows, err := s.q().ListModelProviders(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_model_providers", err.Error())
	}
	return rows, nil
}

func (s *Service) UpdateModelProvider(ctx context.Context, sub authz.Subject, id string, in UpdateModelProviderInput) (sqlc.ModelProvider, error) {
	wsID, err := s.requireModelAdmin(ctx, sub)
	if err != nil {
		return sqlc.ModelProvider{}, err
	}
	var out sqlc.ModelProvider
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		cur, err := q.GetModelProvider(ctx, sqlc.GetModelProviderParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if isNoRows(err) {
				return errNotFound("model_provider", id)
			}
			return newError(httpStatusInternal, "get_model_provider", err.Error())
		}
		params := sqlc.UpdateModelProviderParams{WorkspaceID: wsID, ID: id}
		changed := map[string]any{}
		if in.Name != nil {
			name := strings.TrimSpace(*in.Name)
			if name == "" || len(name) > 64 {
				return errInvalid("invalid_name", "供应商名必填且不超过 64 字符")
			}
			params.Name = &name
			changed["name"] = name
		}
		if in.BaseURL != nil {
			base, reason := ValidateProviderBaseURL(*in.BaseURL, s.modelHostAllowlist())
			if reason != "" {
				return errInvalid("invalid_base_url", "base_url 被拒绝: "+reason).withDetails("reason_code", reason)
			}
			params.BaseUrl = &base
			changed["base_url"] = base
		}
		if in.Enabled != nil {
			params.Enabled = in.Enabled
			changed["enabled"] = *in.Enabled
		}
		if key := strings.TrimSpace(in.APIKey); key != "" {
			if s.secrets == nil {
				return newError(httpStatusInternal, "secrets_not_configured", "密钥信封未装配，无法保存 API key")
			}
			if cur.SecretID != nil && *cur.SecretID != "" {
				// 轮换：行身份连续。归属防线——secret 必须在本空间且是 model 域。
				sec, gerr := q.GetSecretByID(ctx, *cur.SecretID)
				if gerr != nil || sec.WorkspaceID != wsID || sec.Scope != "model" {
					return newError(httpStatusInternal, "model_secret_lost", "供应商密钥行缺失或归属异常")
				}
				if rerr := s.secrets.Rotate(ctx, q, sec.ID, []byte(key)); rerr != nil {
					return newError(httpStatusInternal, "rotate_model_key", "API key 轮换失败")
				}
				changed["key_rotated"] = true
			} else {
				sid, serr := s.secrets.SealScoped(ctx, q, wsID, modelSecretName(id), []byte(key), "model")
				if serr != nil {
					return newError(httpStatusInternal, "seal_model_key", "API key 加密落库失败")
				}
				params.SecretID = &sid
				changed["has_api_key"] = true
			}
		}
		p, err := q.UpdateModelProvider(ctx, params)
		if err != nil {
			if isNoRows(err) {
				return errNotFound("model_provider", id)
			}
			if isUniqueViolation(err) {
				return errConflict("provider_name_taken", "同名供应商已存在")
			}
			return newError(httpStatusInternal, "update_model_provider", err.Error())
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "model_provider.update", "model_provider", p.ID, "", "", changed); aerr != nil {
			return aerr
		}
		out = p
		return nil
	})
	return out, err
}

func (s *Service) DeleteModelProvider(ctx context.Context, sub authz.Subject, id string) error {
	wsID, err := s.requireModelAdmin(ctx, sub)
	if err != nil {
		return err
	}
	return s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		cur, err := q.GetModelProvider(ctx, sqlc.GetModelProviderParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if isNoRows(err) {
				return errNotFound("model_provider", id)
			}
			return newError(httpStatusInternal, "get_model_provider", err.Error())
		}
		if err := q.DeleteModelProvider(ctx, sqlc.DeleteModelProviderParams{WorkspaceID: wsID, ID: id}); err != nil {
			return newError(httpStatusInternal, "delete_model_provider", err.Error())
		}
		// 密钥随行回收（DeleteSecretByID 带 scope='model' 守卫，绝不误删 repo/integration 域）。
		if cur.SecretID != nil && *cur.SecretID != "" {
			if sec, gerr := q.GetSecretByID(ctx, *cur.SecretID); gerr == nil && sec.WorkspaceID == wsID {
				if derr := q.DeleteSecretByID(ctx, sqlc.DeleteSecretByIDParams{WorkspaceID: wsID, ID: sec.ID}); derr != nil {
					return newError(httpStatusInternal, "delete_model_secret", "供应商密钥回收失败")
				}
			}
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "model_provider.delete", "model_provider", id, "", "",
			map[string]any{"name": cur.Name}); aerr != nil {
			return aerr
		}
		return nil
	})
}

// ------------------------------------------------------------- price CRUD（只增）

type CreateModelPriceInput struct {
	Model          string
	PriceIn        int64
	PriceOut       int64
	PriceCacheRead *int64
	Currency       string
	EffectiveFrom  *time.Time
}

// CreateModelPrice 新增一个价目版本。单位 = 微美元 / 每 100 万 token
// （migration 0009 头部钉死口径）；币种 P1a 只支持 USD（cost_microusd 同量纲，
// 混币种聚合是假账）。版本号服务端分配：max+1，客户端不能自选、不能覆盖历史。
func (s *Service) CreateModelPrice(ctx context.Context, sub authz.Subject, in CreateModelPriceInput) (sqlc.ModelPrice, error) {
	wsID, err := s.requireModelAdmin(ctx, sub)
	if err != nil {
		return sqlc.ModelPrice{}, err
	}
	model := strings.TrimSpace(in.Model)
	if model == "" || len(model) > 128 || strings.ContainsAny(model, " \t\r\n") {
		return sqlc.ModelPrice{}, errInvalid("invalid_model", "模型标识必填、不超过 128 字符且不含空白")
	}
	if in.PriceIn < 0 || in.PriceOut < 0 {
		return sqlc.ModelPrice{}, errInvalid("negative_price", "价格不得为负")
	}
	if in.PriceCacheRead != nil && *in.PriceCacheRead < 0 {
		return sqlc.ModelPrice{}, errInvalid("negative_price", "价格不得为负")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	if currency != "USD" {
		return sqlc.ModelPrice{}, errInvalid("currency_unsupported", "P1a 价目只支持 USD（成本单位 microusd）")
	}
	eff := s.now()
	if in.EffectiveFrom != nil {
		eff = *in.EffectiveFrom
	}
	var out sqlc.ModelPrice
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		next, err := q.NextModelPriceVersion(ctx, sqlc.NextModelPriceVersionParams{WorkspaceID: wsID, Model: model})
		if err != nil {
			return newError(httpStatusInternal, "next_price_version", err.Error())
		}
		p, err := q.CreateModelPrice(ctx, sqlc.CreateModelPriceParams{
			ID: ids.New(), WorkspaceID: wsID, Model: model, Version: next + 1,
			PriceIn: in.PriceIn, PriceOut: in.PriceOut, PriceCacheRead: in.PriceCacheRead,
			Currency: currency, EffectiveFrom: eff,
		})
		if err != nil {
			if isUniqueViolation(err) {
				// 同 (model, version) 抢码只可能是并发写；链锁已串行，留作最后防线。
				return errConflict("price_version_taken", "价目版本冲突，请重试")
			}
			return newError(httpStatusInternal, "create_model_price", err.Error())
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "model_price.create", "model_price", p.ID, "", "",
			map[string]any{"model": p.Model, "version": p.Version, "currency": p.Currency,
				"price_in": p.PriceIn, "price_out": p.PriceOut,
				"effective_from": p.EffectiveFrom.UTC().Format(time.RFC3339)}); aerr != nil {
			return aerr
		}
		out = p
		return nil
	})
	return out, err
}

func (s *Service) ListModelPrices(ctx context.Context, sub authz.Subject, model string, limit int32) ([]sqlc.ModelPrice, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "model_price", ""); err != nil {
		return nil, err
	}
	var mfilt *string
	if m := strings.TrimSpace(model); m != "" {
		mfilt = &m
	}
	rows, err := s.q().ListModelPrices(ctx, sqlc.ListModelPricesParams{
		WorkspaceID: wsID, Model: mfilt, Limit: clampLimit(limit),
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_model_prices", err.Error())
	}
	return rows, nil
}

// GetModelPriceByID 读单个价目版本行（成员可读；跨空间按不存在）。
func (s *Service) GetModelPriceByID(ctx context.Context, sub authz.Subject, id string) (sqlc.ModelPrice, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.ModelPrice{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "model_price", id); err != nil {
		return sqlc.ModelPrice{}, err
	}
	p, err := s.q().GetModelPrice(ctx, sqlc.GetModelPriceParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if isNoRows(err) {
			return sqlc.ModelPrice{}, errNotFound("model_price", id)
		}
		return sqlc.ModelPrice{}, newError(httpStatusInternal, "get_model_price", err.Error())
	}
	return p, nil
}

// EffectivePriceAt 返回 at 时刻生效的价目（核验取价同一入口，Web 可用于"当时多少钱"）。
func (s *Service) EffectivePriceAt(ctx context.Context, sub authz.Subject, model string, at time.Time) (sqlc.ModelPrice, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.ModelPrice{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "model_price", ""); err != nil {
		return sqlc.ModelPrice{}, err
	}
	m := strings.TrimSpace(model)
	if m == "" {
		return sqlc.ModelPrice{}, errInvalid("model_required", "查询生效价必须带 model")
	}
	p, err := s.q().EffectiveModelPrice(ctx, sqlc.EffectiveModelPriceParams{
		WorkspaceID: wsID, Model: m, EffectiveFrom: at,
	})
	if err != nil {
		if isNoRows(err) {
			return sqlc.ModelPrice{}, errNotFound("model_price", m)
		}
		return sqlc.ModelPrice{}, newError(httpStatusInternal, "effective_model_price", err.Error())
	}
	return p, nil
}
