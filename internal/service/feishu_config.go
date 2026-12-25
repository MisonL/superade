package service

// MISON-35（M3-E）：飞书集成配置面（workspace admin）。
//
//   - PutFeishuIntegration：app_id + app_secret 经 SecretBox 信封加密落
//     secret(scope=integration)，行上只存 secret_ref；轮换走 Rotate（行身份连续）。
//     动了凭据即清验证态（status=unverified、verified_at=NULL）——旧连通性结论
//     对新凭据不成立；只改群绑定时保留验证态（长连接下一轮重连自然吃到新配置）。
//   - GetFeishuIntegration：只回显脱敏状态（app_id/status/verified_at/
//     secret_configured/绑定与 allowlist），绝不明文回显 app_secret。
//   - VerifyFeishuIntegration：连通性自检 = tenant_access_token（凭据有效）+
//     bot 信息（机器人开启则回写 bot_open_id，供 @机器人精确判定）+
//     长连接 endpoint 申请（本部署可出站建立 WS）。三步真实外呼，任一硬失败
//     如实报、不伪配；成功后 MarkIntegrationVerified。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/store/sqlc"
)

// FeishuBindingInput 是一条群绑定入参。
type FeishuBindingInput struct {
	ChatID    string
	ProjectID string
}

// FeishuConfigInput 是 PUT /api/v1/integrations/feishu 的入参。
// AppSecret 为空表示不改动既有密钥。
type FeishuConfigInput struct {
	AppID        string
	AppSecret    string
	ChatBindings []FeishuBindingInput
	EventKinds   []string
}

// FeishuIntegrationView 是脱敏回显（含 secret_configured，永不含密钥）。
type FeishuIntegrationView struct {
	Provider         string              `json:"provider"`
	Status           string              `json:"status"`
	VerifiedAt       *string             `json:"verified_at"`
	AppID            string              `json:"app_id"`
	BotName          string              `json:"bot_name,omitempty"`
	BotOpenID        string              `json:"bot_open_id,omitempty"`
	SecretConfigured bool                `json:"secret_configured"`
	ChatBindings     []FeishuBindingView `json:"chat_bindings"`
	EventKinds       []string            `json:"event_kinds"`
}

// FeishuBindingView 群绑定回显（project 名不在此透出，前端按 id 取）。
type FeishuBindingView struct {
	ChatID    string `json:"chat_id"`
	ProjectID string `json:"project_id,omitempty"`
}

// PutFeishuIntegration upsert feishu 集成配置（仅 workspace admin/owner 的真人）。
func (s *Service) PutFeishuIntegration(ctx context.Context, sub authz.Subject, in FeishuConfigInput) (FeishuIntegrationView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return FeishuIntegrationView{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbIntegrationManage, "integration", ""); err != nil {
		return FeishuIntegrationView{}, err
	}
	appID := strings.TrimSpace(in.AppID)
	if appID == "" || len(appID) > feishuIDMaxLen || !printableASCII(appID) {
		return FeishuIntegrationView{}, errInvalid("invalid_app_id", "app_id 必填（≤64 个可见 ASCII 字符）")
	}
	secret := strings.TrimSpace(in.AppSecret)
	if len(secret) > feishuIDMaxLen*2 {
		return FeishuIntegrationView{}, errInvalid("invalid_app_secret", "app_secret 过长")
	}
	bindings, err := normalizeFeishuBindings(ctx, s.q(), wsID, sub, in.ChatBindings)
	if err != nil {
		return FeishuIntegrationView{}, err
	}
	kinds, err := normalizeFeishuKinds(in.EventKinds)
	if err != nil {
		return FeishuIntegrationView{}, err
	}

	// 治理写（信封密钥 + 集成行 + 审计）必须同一事务（docs/architecture.md
	// 「业务写 + 审计同事务」，评审 P2）：审计失败则整体回滚，不留下
	// 「凭据已换/配置已改但链上无痕」或「密文覆盖而 integration 行没写」的中间态。
	var row sqlc.Integration
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		existing, gerr := q.GetIntegrationByWorkspace(ctx, sqlc.GetIntegrationByWorkspaceParams{
			WorkspaceID: wsID, Provider: "feishu",
		})
		hasExisting := gerr == nil
		if gerr != nil && !errors.Is(gerr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_integration", gerr.Error())
		}
		// 密钥：给了就落信封（已有行则 Rotate，保行身份连续）；没给沿用。
		secretRef := (*string)(nil)
		if hasExisting {
			secretRef = existing.SecretRef
		}
		if secret != "" {
			if s.secrets == nil {
				return newError(httpStatusInternal, "secret_box_missing", "密钥服务未装配")
			}
			if secretRef != nil && *secretRef != "" {
				if rerr := s.secrets.Rotate(ctx, q, *secretRef, []byte(secret)); rerr != nil {
					return newError(httpStatusInternal, "rotate_integration_secret", rerr.Error())
				}
			} else {
				sid, serr := s.secrets.SealScoped(ctx, q, wsID, "integration:feishu", []byte(secret), "integration")
				if serr != nil {
					return newError(httpStatusInternal, "seal_integration_secret", serr.Error())
				}
				secretRef = &sid
			}
		}
		// 配置合并：凭据变化时旧 bot 身份作废（可能换了应用），只改绑定则保留。
		keepBot := secret == "" && hasExisting
		var prev feishuConfig
		if hasExisting {
			prev, _ = parseFeishuConfig(existing.Config)
		}
		next := feishuConfig{AppID: appID, ChatBindings: bindings, EventKinds: kinds}
		if keepBot {
			next.BotOpenID, next.BotName = prev.BotOpenID, prev.BotName
		}
		raw, merr := json.Marshal(next)
		if merr != nil {
			return newError(httpStatusInternal, "marshal_config", merr.Error())
		}
		if hasExisting && secret == "" {
			row, err = q.UpdateIntegrationConfigOnly(ctx, sqlc.UpdateIntegrationConfigOnlyParams{
				WorkspaceID: wsID, Provider: "feishu", Config: raw,
			})
			if err != nil {
				return newError(httpStatusInternal, "update_integration", err.Error())
			}
		} else {
			status := "unverified"
			if !hasExisting && secret == "" {
				status = "disabled" // 只存了 app_id 没存密钥：不参与自动连接，verify 前不可用
			}
			id := ids.New()
			if hasExisting {
				id = existing.ID
			}
			row, err = q.UpsertIntegrationConfig(ctx, sqlc.UpsertIntegrationConfigParams{
				ID: id, WorkspaceID: wsID, Provider: "feishu", Config: raw,
				SecretRef: secretRef, SignAlgo: "hmac-sha256", HeaderName: "x-signature",
				Status: status,
			})
			if err != nil {
				return newError(httpStatusInternal, "upsert_integration", err.Error())
			}
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "integration.config", "integration", row.ID, "", "",
			map[string]any{"app_id": appID, "chat_bindings": len(bindings), "secret_updated": secret != ""}); aerr != nil {
			return aerr
		}
		return nil
	})
	if err != nil {
		return FeishuIntegrationView{}, err
	}
	return s.feishuViewFromRow(ctx, row)
}

// GetFeishuIntegration 读脱敏视图。未配置返回 404（不是空对象，前端好分支）。
func (s *Service) GetFeishuIntegration(ctx context.Context, sub authz.Subject) (FeishuIntegrationView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return FeishuIntegrationView{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbIntegrationManage, "integration", ""); err != nil {
		return FeishuIntegrationView{}, err
	}
	row, gerr := s.q().GetIntegrationByWorkspace(ctx, sqlc.GetIntegrationByWorkspaceParams{
		WorkspaceID: wsID, Provider: "feishu",
	})
	if errors.Is(gerr, pgx.ErrNoRows) {
		return FeishuIntegrationView{}, errNotFound("integration", "feishu")
	}
	if gerr != nil {
		return FeishuIntegrationView{}, newError(httpStatusInternal, "get_integration", gerr.Error())
	}
	return s.feishuViewFromRow(ctx, row)
}

// VerifyFeishuIntegration 连通性自检。成功置 active + verified_at 并回写 bot 身份；
// 失败保持/回落 unverified，如实返回失败步骤。
func (s *Service) VerifyFeishuIntegration(ctx context.Context, sub authz.Subject) (map[string]any, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbIntegrationManage, "integration", ""); err != nil {
		return nil, err
	}
	q := s.q()
	row, gerr := q.GetIntegrationByWorkspace(ctx, sqlc.GetIntegrationByWorkspaceParams{
		WorkspaceID: wsID, Provider: "feishu",
	})
	if errors.Is(gerr, pgx.ErrNoRows) {
		return nil, errNotFound("integration", "feishu")
	}
	if gerr != nil {
		return nil, newError(httpStatusInternal, "get_integration", gerr.Error())
	}
	cfg, cerr := parseFeishuConfig(row.Config)
	if cerr != nil || cfg.AppID == "" {
		return nil, errInvalid("integration_unconfigured", "尚未配置 app_id")
	}
	if row.SecretRef == nil || *row.SecretRef == "" || s.secrets == nil {
		return nil, errInvalid("integration_unconfigured", "尚未配置 app_secret")
	}
	secret, oerr := s.secrets.Open(ctx, q, *row.SecretRef)
	if oerr != nil {
		return nil, newError(httpStatusInternal, "open_integration_secret", "集成密钥不可解出")
	}
	api := feishu.API{BaseURL: s.feishuAPIBase()}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second) // 30s 总预算，防自检挂死
	defer cancel()

	out := map[string]any{"provider": "feishu", "app_id": cfg.AppID}
	token, terr := api.TenantToken(vctx, cfg.AppID, string(secret))
	if terr != nil {
		out["token_verified"] = false
		out["failure"] = "tenant_access_token"
		out["reason"] = feishuFailureText(terr)
		_ = s.writeAuditTxStyle(ctx, wsID, sub, "integration.verify_failed", "integration", row.ID,
			map[string]any{"failure": out["failure"], "reason": out["reason"]})
		return out, newError(http.StatusUnprocessableEntity, "integration_verify_failed",
			"飞书凭据校验失败（见 details.reason）").
			withDetails("failure", "tenant_access_token", "reason", feishuFailureText(terr))
	}
	out["token_verified"] = true

	botOK := false
	var botOpenID, botName string
	if bot, berr := api.BotInfo(vctx, token); berr == nil && strings.TrimSpace(bot.OpenID) != "" {
		botOK, botOpenID, botName = true, strings.TrimSpace(bot.OpenID), strings.TrimSpace(bot.AppName)
		out["bot_open_id"], out["bot_name"] = botOpenID, botName
	} else if berr != nil {
		out["bot_note"] = "机器人信息不可读（未开启或权限不足）：@机器人判定退化为宽松模式"
	}

	if _, eerr := api.LongConnEndpoint(vctx, cfg.AppID, string(secret)); eerr != nil {
		out["longconn"] = false
		out["failure"] = "ws_endpoint"
		out["reason"] = feishuFailureText(eerr)
		_ = s.writeAuditTxStyle(ctx, wsID, sub, "integration.verify_failed", "integration", row.ID,
			map[string]any{"failure": out["failure"], "reason": out["reason"]})
		return out, newError(http.StatusUnprocessableEntity, "integration_verify_failed",
			"长连接通道申请失败（应用可能未开启事件订阅长连接模式，见 details.reason）").
			withDetails("failure", "ws_endpoint", "reason", feishuFailureText(eerr))
	}
	out["longconn"] = true

	// 外呼已完成；bot 回写 + 置 active + 审计同一事务（评审 P2：治理写与留痕原子）。
	// 与并发 PUT 的窗口（配置以本次读到的 cfg 为底）由管理员低频操作容忍，
	// 且并发 PUT 会清验证态、下一轮 verify 会重新收敛。
	cfg.BotOpenID, cfg.BotName = botOpenID, botName
	if !botOK {
		cfg.BotOpenID, cfg.BotName = "", "" // 读不到 bot 即清空旧结论，不残留上一应用身份
	}
	raw, merr := json.Marshal(cfg)
	if merr != nil {
		return nil, newError(httpStatusInternal, "marshal_config", merr.Error())
	}
	if werr := s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, uerr := q.UpdateIntegrationConfigOnly(ctx, sqlc.UpdateIntegrationConfigOnlyParams{
			WorkspaceID: wsID, Provider: "feishu", Config: raw,
		}); uerr != nil {
			return newError(httpStatusInternal, "update_integration_config", uerr.Error())
		}
		if _, verr := q.MarkIntegrationVerified(ctx, sqlc.MarkIntegrationVerifiedParams{
			WorkspaceID: wsID, Provider: "feishu",
		}); verr != nil {
			return newError(httpStatusInternal, "mark_integration_verified", verr.Error())
		}
		_, aerr := s.appendAudit(ctx, tx, wsID, sub, "integration.verify", "integration", row.ID, "", "",
			map[string]any{"app_id": cfg.AppID, "bot_bound": botOK, "longconn": true})
		return aerr
	}); werr != nil {
		return nil, werr
	}
	out["status"] = "active"
	return out, nil
}

func (s *Service) feishuViewFromRow(ctx context.Context, row sqlc.Integration) (FeishuIntegrationView, error) {
	cfg, _ := parseFeishuConfig(row.Config) // 行由本服务写入；坏 JSON 只降级为空配置回显
	view := FeishuIntegrationView{
		Provider: "feishu", Status: row.Status, AppID: cfg.AppID,
		BotName: cfg.BotName, BotOpenID: cfg.BotOpenID,
		SecretConfigured: row.SecretRef != nil && *row.SecretRef != "",
		ChatBindings:     []FeishuBindingView{},
		EventKinds:       cfg.EventKinds,
	}
	if view.EventKinds == nil {
		view.EventKinds = []string{}
	}
	for _, b := range cfg.ChatBindings {
		view.ChatBindings = append(view.ChatBindings, FeishuBindingView{ChatID: b.ChatID, ProjectID: b.ProjectID})
	}
	if row.VerifiedAt != nil {
		str := row.VerifiedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		view.VerifiedAt = &str
	}
	return view, nil
}

func normalizeFeishuBindings(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject,
	in []FeishuBindingInput) ([]feishuChatBinding, error) {
	if len(in) > feishuMaxChatBindings {
		return nil, errInvalid("too_many_bindings", "群绑定最多 "+strconv.Itoa(feishuMaxChatBindings)+" 条")
	}
	seen := map[string]bool{}
	out := make([]feishuChatBinding, 0, len(in))
	for _, b := range in {
		chat := strings.TrimSpace(b.ChatID)
		if chat == "" || len(chat) > feishuIDMaxLen || !printableASCII(chat) {
			return nil, errInvalid("invalid_chat_id", "chat_id 非法（≤64 可见 ASCII）")
		}
		if seen[chat] {
			return nil, errInvalid("duplicate_chat_binding", "同一 chat_id 不能重复绑定")
		}
		seen[chat] = true
		proj := strings.TrimSpace(b.ProjectID)
		if proj != "" {
			// 绑到读不到的项目 = 不存在；私有项目对 admin 可见（canBypassProjects）。
			if _, err := guardProject(ctx, q, wsID, sub, proj); err != nil {
				return nil, err
			}
		}
		out = append(out, feishuChatBinding{ChatID: chat, ProjectID: proj})
	}
	return out, nil
}

func normalizeFeishuKinds(in []string) ([]string, error) {
	if len(in) > feishuMaxEventKinds {
		return nil, errInvalid("too_many_event_kinds", "event_kinds 最多 "+strconv.Itoa(feishuMaxEventKinds)+" 项")
	}
	out := make([]string, 0, len(in))
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k == "" || len(k) > feishuIDMaxLen || !printableASCII(k) {
			return nil, errInvalid("invalid_event_kind", "事件类型名非法")
		}
		out = append(out, k)
	}
	return out, nil
}

// writeAuditTxStyle 单事务写一条管理员操作审计（配置/自检留痕，链规范同 CreateIssue）。
func (s *Service) writeAuditTxStyle(ctx context.Context, wsID string, sub authz.Subject,
	verb, objType, objID string, payload map[string]any) error {
	return s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		_, err := s.appendAudit(ctx, tx, wsID, sub, verb, objType, objID, "", "", payload)
		return err
	})
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// feishuFailureText 把远端错误收成短文本（不含 URL/密钥；APIError 已保证）。
func feishuFailureText(err error) string {
	return truncateRunes(err.Error(), 160)
}
