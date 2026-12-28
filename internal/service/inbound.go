package service

// 入站回调三要件（MISON-12 / SPEC-P1-03 §0）：
//   (a) provider 侧 HMAC 验签（算法/头名取自 integration/repo_webhook 行）+ 时间窗 ±300s
//       + event_id 去重（external_event_dedup）；
//   (b) 事件类型 allowlist（未知丢弃并记事件脊柱）；
//   (c) 外部身份映射：payload.external_user_id 必须命中 external_identity，
//       未绑定进 pending_claim —— 绑定前不得建 issue/起 run（本路径不产生任何 run）。
// 任一要件不过 → 401/403 且写事件脊柱；通过也写脊柱（谁在何时递了什么）。
//
// 约定（自拟契约，非任何第三方协议）：
//   签名头 = 行.header_name，值 = hmac-sha256(ts || "." || body) 的 hex/base64，容忍 "sha256=" 前缀；
//   时间戳头 = X-Event-Timestamp（unix 秒），必须存在且与服务器相差 ≤300s；
//   事件 id  = X-Event-Id 头或 payload.event_id，缺省回落 sha256(body) 前 32 位。
// MISON-30 起按行.sign_algo 分派：gitee-sign 走 Gitee 仓库 WebHook 原生验签
// （X-Gitee-Token = base64(HMAC-SHA256(timestamp + LF + secret))，timestamp 取
// X-Gitee-Timestamp 毫秒；事件名/身份从 Gitee payload 归一）；时间窗、去重、
// allowlist、身份映射要件不变。
// MISON-35（M3-E）起，飞书出站长连接入口与 HTTP 入口共用同一份三要件判定
// （applyInboundChecks：allowlist + 身份映射，判定不过照写事件脊柱，不为飞书旁路）。
// 两入口的差量只在要件 (a) 的承载方式：HTTP 走逐条 HMAC 验签，去重先落
// external_event_dedup；长连接的凭据认证发生在建连（AppID/AppSecret 换 endpoint、
// 平台按应用鉴权下发帧），事件级再核 payload.app_id 与配置一致，去重改在
// 建 issue 的事务内落行（评审 P0：ACK/落库必须与业务写原子，见 feishu_inbound.go）。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

// inboundClockSkew 是时间窗硬参数（SPEC-P1-03 §0：±300s）。
const inboundClockSkew = 300 * time.Second

// SecretBox 是 service 用到的信封加密最小面（webhook secret 的存与取；
// MISON-23 扩到 model 域密钥的存、轮换）。
type SecretBox interface {
	Seal(ctx context.Context, q *sqlc.Queries, wsID, name string, plaintext []byte) (secretID string, err error)
	// SealScoped 指定 secret.scope（repo|model|...）；调用方负责 scope 合法性，
	// 库侧 CHECK 兜底。明文只在参数里过境，任何出口不回显。
	SealScoped(ctx context.Context, q *sqlc.Queries, wsID, name string, plaintext []byte, scope string) (secretID string, err error)
	// Rotate 原地覆盖既有 secret 行的密文（BYO key 轮换：行身份连续，历史审计指向不悬空）。
	Rotate(ctx context.Context, q *sqlc.Queries, secretID string, plaintext []byte) error
	Open(ctx context.Context, q *sqlc.Queries, secretID string) ([]byte, error)
}

// EnvelopeSecrets 用 crypto.Envelope 实现 SecretBox；encryption_key 行按需补齐
// （与 identity 包同口径：provider=local_file, version=1）。
type EnvelopeSecrets struct {
	Env *crypto.Envelope
}

const (
	secretKeyProvider = "local_file"
	secretKeyVersion  = int32(1)
)

func (b *EnvelopeSecrets) keyID(ctx context.Context, q *sqlc.Queries) (string, error) {
	if b.Env == nil {
		return "", errors.New("service: envelope not configured")
	}
	key, err := q.CreateEncryptionKey(ctx, sqlc.CreateEncryptionKeyParams{
		ID: ids.New(), Provider: secretKeyProvider, KeyVersion: secretKeyVersion,
		Alg: "AES-256-GCM", Active: true,
	})
	if err == nil {
		return key.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) { // ON CONFLICT DO NOTHING -> 无返回行
		return "", err
	}
	found, gerr := q.GetEncryptionKey(ctx, sqlc.GetEncryptionKeyParams{
		Provider: secretKeyProvider, KeyVersion: secretKeyVersion,
	})
	if gerr != nil {
		return "", fmt.Errorf("service: encryption key: %w", gerr)
	}
	return found.ID, nil
}

func (b *EnvelopeSecrets) Seal(ctx context.Context, q *sqlc.Queries, wsID, name string, plaintext []byte) (string, error) {
	return b.SealScoped(ctx, q, wsID, name, plaintext, "repo")
}

func (b *EnvelopeSecrets) SealScoped(ctx context.Context, q *sqlc.Queries, wsID, name string, plaintext []byte, scope string) (string, error) {
	keyID, err := b.keyID(ctx, q)
	if err != nil {
		return "", err
	}
	ct, err := b.Env.Encrypt(keyID, plaintext)
	if err != nil {
		return "", err
	}
	sec, err := q.CreateSecret(ctx, sqlc.CreateSecretParams{
		ID: ids.New(), WorkspaceID: wsID, Name: name, Ciphertext: ct, KeyID: keyID, Scope: scope,
	})
	if err != nil {
		return "", err
	}
	return sec.ID, nil
}

// Rotate 覆盖同一行的密文；secret 行必须已存在（调用方先按 workspace 校验归属）。
func (b *EnvelopeSecrets) Rotate(ctx context.Context, q *sqlc.Queries, secretID string, plaintext []byte) error {
	keyID, err := b.keyID(ctx, q)
	if err != nil {
		return err
	}
	ct, err := b.Env.Encrypt(keyID, plaintext)
	if err != nil {
		return err
	}
	return q.UpdateSecretCiphertext(ctx, sqlc.UpdateSecretCiphertextParams{
		ID: secretID, Ciphertext: ct, KeyID: keyID,
	})
}

func (b *EnvelopeSecrets) Open(ctx context.Context, q *sqlc.Queries, secretID string) ([]byte, error) {
	sec, err := q.GetSecretByID(ctx, secretID)
	if err != nil {
		return nil, err
	}
	return b.Env.Decrypt(sec.KeyID, sec.Ciphertext)
}

// InboundVerdict 是一次入站处理的对外结果（handler 直接按 Status/Body 回复）。
type InboundVerdict struct {
	Status int
	Body   map[string]any
}

// inboundEvent 是入站 payload 的最小投影（自拟契约）。
type inboundEvent struct {
	Event          string `json:"event"`
	EventID        string `json:"event_id"`
	ExternalUserID string `json:"external_user_id"`
}

// webhookConfig 是一次验签所需的全部配置（来自 repo_webhook 或 integration 行）。
type webhookConfig struct {
	WorkspaceID string
	Provider    string
	Target      string // repo id 或 integration id（审计 objID）
	// RepoID 仅仓库回调通道非空（MISON-43：merge_request/pipeline 事件据此排一次
	// PR 状态回流读回；integration 通道没有仓库归属，只留审计）。
	RepoID     string
	SignAlgo   string
	HeaderName string
	SecretRef  string
	EventKinds []string
	AllowAny   bool // integration.config.allow_all_events（仅显式开启时放宽 allowlist）
}

// HandleRepoWebhook 处理 POST /api/v1/repos/{id}/webhook（三要件全套）。
func (s *Service) HandleRepoWebhook(ctx context.Context, repoID string, header http.Header, body []byte) (InboundVerdict, error) {
	repo, err := s.q().GetRepoByID(ctx, repoID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 未知 repo id：无法归属空间，只能拒绝 + 应用日志（链是按空间的，不跨空间写）。
			return rejectInbound(http.StatusUnauthorized, "repo_not_found", "仓库不存在"), nil
		}
		return InboundVerdict{}, newError(httpStatusInternal, "get_repo", err.Error())
	}
	hook, err := s.q().GetRepoWebhookByRepo(ctx, repo.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			v := rejectInbound(http.StatusUnauthorized, "webhook_unconfigured",
				"该仓库尚未通过 /repos/{id}/verify 配置 webhook 密钥")
			s.auditInboundBestEffort(ctx, repo.WorkspaceID, repo.HostKind, repo.ID, "inbound.reject", v.Body)
			return v, nil
		}
		return InboundVerdict{}, newError(httpStatusInternal, "get_repo_webhook", err.Error())
	}
	cfg := webhookConfig{
		WorkspaceID: repo.WorkspaceID, Provider: repo.HostKind, Target: repo.ID,
		RepoID:   repo.ID,
		SignAlgo: hook.SignAlgo, HeaderName: hook.HeaderName,
		SecretRef: derefStr(hook.SecretRef), EventKinds: hook.EventKinds,
	}
	return s.processInbound(ctx, cfg, header, body)
}

// HandleIntegrationEvent 处理 POST /api/v1/integrations/{provider}/events。
func (s *Service) HandleIntegrationEvent(ctx context.Context, provider string, header http.Header, body []byte) (InboundVerdict, error) {
	if !knownProvider(provider) {
		return rejectInbound(http.StatusUnauthorized, "unknown_provider", "provider 不在支持列表"), nil
	}
	rows, err := s.q().ListIntegrationsByProvider(ctx, provider)
	if err != nil {
		return InboundVerdict{}, newError(httpStatusInternal, "list_integrations", err.Error())
	}
	if len(rows) == 0 {
		return rejectInbound(http.StatusUnauthorized, "integration_not_found", "该 provider 未配置"), nil
	}
	if len(rows) > 1 {
		// 多空间共用 provider：P1a 最小集无法按事件体归属空间，显式拒绝而非猜。
		return rejectInbound(http.StatusForbidden, "provider_ambiguous",
			"该 provider 被多个 workspace 配置，暂不支持归属判定"), nil
	}
	it := rows[0]
	allow, kinds := integrationAllowlist(it.Config, provider)
	cfg := webhookConfig{
		WorkspaceID: it.WorkspaceID, Provider: provider, Target: it.ID,
		SignAlgo: it.SignAlgo, HeaderName: it.HeaderName,
		SecretRef: derefStr(it.SecretRef), EventKinds: kinds, AllowAny: allow,
	}
	return s.processInbound(ctx, cfg, header, body)
}

func knownProvider(p string) bool {
	switch p {
	case "feishu", "wecom", "dingtalk", "gitlab", "gitee", "slack":
		return true
	}
	return false
}

// processInbound 是三要件的串行执行器（HTTP 入口）。拒绝也写事件脊柱；系统故障返回 error。
func (s *Service) processInbound(ctx context.Context, cfg webhookConfig, header http.Header, body []byte) (InboundVerdict, error) {
	// —— (a) 验签 + 时间窗 ——
	verdict, ev, err := s.verifySignature(ctx, cfg, header, body)
	if err != nil {
		return InboundVerdict{}, err
	}
	if verdict != nil {
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, cfg.Provider, cfg.Target, "inbound.reject", verdict.Body)
		return *verdict, nil
	}
	// 事件 id（同 (a) 要件内的去重键）。
	eventID := strings.TrimSpace(header.Get("X-Event-Id"))
	if eventID == "" {
		eventID = strings.TrimSpace(ev.EventID)
	}
	if eventID == "" {
		sum := sha256.Sum256(body)
		eventID = hex.EncodeToString(sum[:])[:32]
	}
	verdict, ident, err := s.applyInboundGate(ctx, cfg, eventID, ev)
	if verdict == nil {
		return InboundVerdict{}, err
	}
	if InboundVerdictLabel(*verdict) == "accept" {
		// HTTP 入口的接受留痕（谁在何时递了什么）。
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, cfg.Provider, cfg.Target, "inbound.accept", map[string]any{
			"event": ev.Event, "event_id": eventID, "identity": ident.State,
		})
		// MISON-43：仓库回调通道的 merge_request/pipeline 事件排一次 PR 状态读回。
		// 事件只是提示（不可信输入），事实在 pr_sync_job 被泵消费时的 VCS 读回里
		// 产生。入队失败只记日志、不拖 200 回执：下一次事件或手动 sync 都能补上。
		if cfg.RepoID != "" && prRefFlowEvent(ev.Event) {
			if qerr := s.EnqueuePRSyncJob(ctx, cfg.WorkspaceID, cfg.RepoID); qerr != nil {
				s.logf("inbound: PR 回流读回入队失败 repo=%s event=%s err=%v", cfg.RepoID, ev.Event, qerr)
			}
		}
	}
	return *verdict, err
}

// prRefFlowEvent 判定入站事件是否与 PR 生命周期状态相关（词表按 provider 归一后的
// canonical 事件名）：只有这两类值得触发读回，push 等事件不改 PR 行。
func prRefFlowEvent(event string) bool {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "merge_request", "pull_request", "pipeline":
		return true
	}
	return false
}

// inboundIdentity 是 (c) 要件的判定明细：state ∈ bound|machine|pending_claim；
// bound 时携带映射到的 workspace 用户。
type inboundIdentity struct {
	State  string
	UserID string
}

// applyInboundGate 是 HTTP 回调入口的管道尾：(a) event_id 去重先落（该入口没有
// 业务事务，事件声明先记是终态语义），再进共用检查段 applyInboundChecks。
// 飞书长连接不走这里——它的去重与建单在同一业务事务里原子落库（P0 修复：
// 先 ACK+去重、后建单会在滚动重启时永久吞掉事件），只复用检查段。
// 返回 nil verdict 表示系统错误。
func (s *Service) applyInboundGate(ctx context.Context, cfg webhookConfig, eventID string, ev inboundEvent) (*InboundVerdict, inboundIdentity, error) {
	ident := inboundIdentity{State: "machine"}
	// —— (a) 事件 id 去重 ——
	if _, derr := s.q().InsertEventDedup(ctx, sqlc.InsertEventDedupParams{
		ID: ids.New(), WorkspaceID: cfg.WorkspaceID, Provider: cfg.Provider, ExternalEventID: eventID,
	}); derr != nil {
		if isUniqueViolation(derr) {
			v := InboundVerdict{Status: http.StatusOK, Body: map[string]any{"status": "duplicate"}}
			return &v, ident, nil
		}
		if !errors.Is(derr, pgx.ErrNoRows) {
			return nil, ident, newError(httpStatusInternal, "insert_dedup", derr.Error())
		}
	}
	return s.applyInboundChecks(ctx, cfg, eventID, ev, ident)
}

// applyInboundChecks 是两条入站入口共用的 (b) allowlist + (c) 身份映射段。
// 只负责：拒绝/挂起/丢弃时写脊柱、返回判定与身份明细；不写 accept 留痕、
// 不做去重落库——接受留痕由入口方在自身完成语义（HTTP 回执 / WS 建单事务
// 提交）之后补记，避免「链上 accepted 但业务没发生」的窗口。
func (s *Service) applyInboundChecks(ctx context.Context, cfg webhookConfig, eventID string, ev inboundEvent, ident inboundIdentity) (*InboundVerdict, inboundIdentity, error) {
	// —— (b) 事件类型 allowlist ——
	if !ev.allow(cfg) {
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, cfg.Provider, cfg.Target, "inbound.dropped", map[string]any{
			"event": ev.Event, "event_id": eventID, "reason": "event_not_allowlisted",
		})
		v := InboundVerdict{Status: http.StatusAccepted, Body: map[string]any{
			"status": "dropped", "reason": "event_not_allowlisted"}}
		return &v, ident, nil
	}
	// —— (c) 外部身份映射 ——
	if ev.ExternalUserID != "" {
		ext, qerr := s.q().GetExternalIdentity(ctx, sqlc.GetExternalIdentityParams{
			WorkspaceID: cfg.WorkspaceID, Provider: cfg.Provider, ExternalUserID: ev.ExternalUserID,
		})
		switch {
		case qerr == nil && ext.UserID != nil && *ext.UserID != "":
			ident = inboundIdentity{State: "bound", UserID: *ext.UserID}
		case qerr != nil && !errors.Is(qerr, pgx.ErrNoRows):
			return nil, ident, newError(httpStatusInternal, "get_external_identity", qerr.Error())
		default:
			// 未绑定：落/复用 pending_claim，绑定前绝不起 run/建单。
			if _, gerr := s.q().GetPendingClaim(ctx, sqlc.GetPendingClaimParams{
				WorkspaceID: cfg.WorkspaceID, Provider: cfg.Provider, ExternalUserID: ev.ExternalUserID,
			}); gerr != nil {
				if !errors.Is(gerr, pgx.ErrNoRows) {
					return nil, ident, newError(httpStatusInternal, "get_pending_claim", gerr.Error())
				}
				payload, _ := json.Marshal(map[string]any{"event": ev.Event, "event_id": eventID})
				if _, ierr := s.q().InsertPendingClaim(ctx, sqlc.InsertPendingClaimParams{
					ID: ids.New(), WorkspaceID: cfg.WorkspaceID, Provider: cfg.Provider,
					ExternalUserID: ev.ExternalUserID, Payload: payload,
				}); ierr != nil && !isUniqueViolation(ierr) {
					return nil, ident, newError(httpStatusInternal, "insert_pending_claim", ierr.Error())
				}
			}
			s.auditInboundBestEffort(ctx, cfg.WorkspaceID, cfg.Provider, cfg.Target, "inbound.pending_claim", map[string]any{
				"event": ev.Event, "event_id": eventID, "external_user_id": ev.ExternalUserID,
			})
			ident.State = "pending_claim"
			v := InboundVerdict{Status: http.StatusAccepted, Body: map[string]any{
				"status": "pending_claim",
				"note":   "外部身份未绑定；绑定前不会起 run",
			}}
			return &v, ident, nil
		}
	}
	// allowlist + 身份均通过：接受（未留痕——留痕时机由入口方决定）。
	v := InboundVerdict{Status: http.StatusOK, Body: map[string]any{"status": "accepted"}}
	return &v, ident, nil
}

// InboundVerdictLabel 把 InboundVerdict 归一到指标枚举（与 handler 回复共用口径；
// WS 入口在 service 层记账时也走它，避免两处映射漂移）。
func InboundVerdictLabel(v InboundVerdict) string {
	if _, hasErr := v.Body["error"]; hasErr {
		return "reject"
	}
	if st, ok := v.Body["status"].(string); ok {
		switch st {
		case "accepted":
			return "accept"
		case "duplicate":
			return "duplicate"
		case "dropped":
			return "dropped"
		case "pending_claim":
			return "pending_claim"
		}
	}
	return "reject"
}

func (e inboundEvent) allow(cfg webhookConfig) bool {
	if strings.TrimSpace(e.Event) == "" {
		return false
	}
	if cfg.AllowAny {
		return true
	}
	for _, k := range cfg.EventKinds {
		if strings.EqualFold(k, e.Event) {
			return true
		}
	}
	return false
}

// verifySignature 执行要件 (a) 的验签与时间窗；返回 (拒绝 verdict, 解析出的事件, 系统错误)。
// sign_algo 决定验签分支：hmac-sha256 = 三要件自拟契约；gitee-sign = Gitee 仓库 WebHook
// 官方签名（两分支共用同一密钥信封、同一时间窗与同一去重/allowlist 管道）。
func (s *Service) verifySignature(ctx context.Context, cfg webhookConfig, header http.Header, body []byte) (*InboundVerdict, inboundEvent, error) {
	var ev inboundEvent
	bad := func(status int, code, msg string) *InboundVerdict {
		return &InboundVerdict{Status: status, Body: map[string]any{"error": code, "message": msg}}
	}
	giteeMode := strings.EqualFold(cfg.SignAlgo, vcs.GiteeSignAlgo)
	if !giteeMode && !strings.EqualFold(cfg.SignAlgo, "hmac-sha256") {
		return bad(http.StatusUnauthorized, "unsupported_sign_algo", "sign_algo 仅支持 hmac-sha256 / gitee-sign"), ev, nil
	}
	if cfg.SecretRef == "" {
		return bad(http.StatusUnauthorized, "secret_missing", "回调密钥未配置"), ev, nil
	}
	if s.secrets == nil {
		return nil, ev, newError(httpStatusInternal, "secret_box_missing", "密钥服务未装配")
	}
	secret, err := s.secrets.Open(ctx, s.q(), cfg.SecretRef)
	if err != nil {
		return bad(http.StatusUnauthorized, "secret_unreadable", "回调密钥不可解出"), ev, nil
	}
	if giteeMode {
		return s.verifyGiteeSignature(cfg, secret, header, body)
	}
	sigHdr := strings.TrimSpace(header.Get(cfg.HeaderName))
	if sigHdr == "" {
		return bad(http.StatusUnauthorized, "signature_missing", "缺少签名头"), ev, nil
	}
	tsRaw := strings.TrimSpace(header.Get("X-Event-Timestamp"))
	ts, terr := strconv.ParseInt(tsRaw, 10, 64)
	if terr != nil {
		return bad(http.StatusUnauthorized, "timestamp_missing", "缺少或非法的 X-Event-Timestamp"), ev, nil
	}
	d := s.now().Sub(time.Unix(ts, 0))
	if d < 0 {
		d = -d
	}
	if d > inboundClockSkew {
		return bad(http.StatusUnauthorized, "timestamp_stale", "时间窗超过 ±300s，疑似重放"), ev, nil
	}
	want := hmacSHA256(secret, []byte(fmt.Sprintf("%s.%s", tsRaw, string(body))))
	got := strings.TrimPrefix(sigHdr, "sha256=")
	gotBytes, gerr := decodeSig32(got)
	if gerr != nil {
		return bad(http.StatusUnauthorized, "signature_malformed", "签名格式非法"), ev, nil
	}
	if !hmac.Equal(want, gotBytes) {
		return bad(http.StatusUnauthorized, "signature_invalid", "HMAC 校验失败"), ev, nil
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return bad(http.StatusBadRequest, "invalid_json", "事件体不是合法 JSON"), ev, nil
	}
	return nil, ev, nil
}

// verifyGiteeSignature 是 gitee-sign 的要件 (a) 分支：Gitee 以毫秒时间戳头 + 签名头投递，
// 签名算法与头名解析委托 vcs 适配层（Gitee 公开文档口径）。事件名与外部身份在此归一进
// canonical 词表（push/merge_request/... + sender.login），随后的去重、allowlist、
// 身份映射与 hmac-sha256 分支共用同一条 processInbound 管道。
// 时间窗仍取三要件统一的 ±300s——比 Gitee 自身声明的 1 小时严格，防换体重放的敞口。
func (s *Service) verifyGiteeSignature(cfg webhookConfig, secret []byte, header http.Header, body []byte) (*InboundVerdict, inboundEvent, error) {
	var ev inboundEvent
	bad := func(status int, code, msg string) *InboundVerdict {
		return &InboundVerdict{Status: status, Body: map[string]any{"error": code, "message": msg}}
	}
	headerName := strings.TrimSpace(cfg.HeaderName)
	if headerName == "" {
		headerName = "X-Gitee-Token"
	}
	tokenHdr := strings.TrimSpace(header.Get(headerName))
	if tokenHdr == "" {
		return bad(http.StatusUnauthorized, "signature_missing", "缺少 Gitee 签名头"), ev, nil
	}
	sig, ts := vcs.GiteeTokenParts(tokenHdr, header.Get("X-Gitee-Timestamp"))
	if ts == "" {
		return bad(http.StatusUnauthorized, "timestamp_missing", "缺少或非法的 X-Gitee-Timestamp"), ev, nil
	}
	ms, terr := strconv.ParseInt(ts, 10, 64)
	if terr != nil {
		return bad(http.StatusUnauthorized, "timestamp_missing", "X-Gitee-Timestamp 不是毫秒时间戳"), ev, nil
	}
	d := s.now().Sub(time.UnixMilli(ms))
	if d < 0 {
		d = -d
	}
	if d > inboundClockSkew {
		return bad(http.StatusUnauthorized, "timestamp_stale", "时间窗超过 ±300s，疑似重放"), ev, nil
	}
	if !vcs.VerifyGiteeSignature(string(secret), sig, ts) {
		return bad(http.StatusUnauthorized, "signature_invalid", "Gitee 签名校验失败"), ev, nil
	}
	gp, perr := vcs.ParseGiteeWebhookPayload(header, body)
	if perr != nil {
		return bad(http.StatusBadRequest, "invalid_json", "事件体不是合法 JSON"), ev, nil
	}
	ev = inboundEvent{Event: gp.Event, ExternalUserID: gp.SenderID}
	return nil, ev, nil
}

func hmacSHA256(secret, msg []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write(msg)
	return m.Sum(nil)
}

// decodeSig32 兼容 hex 与 base64 两种签名编码（provider 差异）。
func decodeSig32(v string) ([]byte, error) {
	if b, err := hex.DecodeString(v); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == 32 {
		return b, nil
	}
	return nil, errors.New("signature encoding not hex/base64(32 bytes)")
}

// auditInboundBestEffort 把一次入站判定写进事件脊柱。审计失败不回滚入站判定，
// 但必须进服务端日志 —— "留痕失败"本身就是要暴露的事实。
func (s *Service) auditInboundBestEffort(ctx context.Context, wsID, provider, target, verb string, payload map[string]any) {
	if wsID == "" {
		return
	}
	sub := authz.Subject{ActorType: "system", ActorID: "inbound:" + provider, WorkspaceID: wsID}
	err := s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, lerr := q.LockChainHead(ctx, wsID); lerr != nil {
			return newError(httpStatusInternal, "lock_chain", lerr.Error())
		}
		_, aerr := s.appendAudit(ctx, tx, wsID, sub, verb, "external_event", target, "", "", payload)
		return aerr
	})
	if err != nil {
		observability.Logger(ctx).ErrorContext(ctx, "inbound audit failed",
			"workspace_id", wsID, "verb", verb, "target", target, "err", err)
	}
}

func rejectInbound(status int, code, msg string) InboundVerdict {
	return InboundVerdict{Status: status, Body: map[string]any{"error": code, "message": msg}}
}

// integrationAllowlist 读取 integration.config 的回调配置：
// event_kinds 数组、allow_all_events 布尔。缺省 allowlist 按 provider 分派：
// 仓库类通道沿用事件三件套（MISON-12 口径）；飞书长连接只承诺建单来源事件，
// 其它类型必须显式加 allowlist（未知类型丢弃并记脊柱，不静默放行）。
func integrationAllowlist(raw []byte, provider string) (allowAny bool, kinds []string) {
	var cfg map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &cfg)
	}
	if v, ok := cfg["allow_all_events"].(bool); ok && v {
		allowAny = true
	}
	if arr, ok := cfg["event_kinds"].([]any); ok {
		for _, v := range arr {
			if str, ok := v.(string); ok {
				kinds = append(kinds, str)
			}
		}
	}
	if len(kinds) == 0 && !allowAny {
		if provider == "feishu" {
			kinds = []string{"im.message.receive_v1"}
		} else {
			kinds = []string{"pipeline", "merge_request", "push"}
		}
	}
	return allowAny, kinds
}

// VerifyRepo 处理 POST /api/v1/repos/{id}/verify（SPEC-P1-03 §1 接入组）：
// token 校验 -> 生成/复用 webhook 密钥（信封落 secret 表）-> 落 repo_webhook 行 ->
// 配了回调基址时自动在代码托管侧建 hook。任何一步失败都如实返回原因，不伪配。
func (s *Service) VerifyRepo(ctx context.Context, sub authz.Subject, repoID string) (map[string]any, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	// MISON-48：verify 整口收 integration.manage（user-only + owner/admin，与飞书集成
	// 配置同口径）——它铸 HMAC secret、写 repo_webhook 验签配置、拿仓库真实凭据外呼宿主，
	// 属 ADR-019 点名的「外部入站验签」信任面；此前挂在通用 update 上，agent 可触发重配。
	if err := s.authorize(ctx, sub, authz.VerbIntegrationManage, "repo", repoID); err != nil {
		return nil, err
	}
	q := s.q()
	repo, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: repoID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("repo", repoID)
		}
		return nil, newError(httpStatusInternal, "get_repo", err.Error())
	}
	ref, err := s.vcsRefFor(ctx, q, repo)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"repo_id": repo.ID, "vcs": repo.HostKind}
	// token 校验：客户端支持 Ping 才验；不支持就明说"未验证"，绝不标 verified。
	tokenVerified := false
	if pinger, ok := s.vcs.(vcs.Pinger); ok {
		if perr := pinger.Ping(ctx, ref); perr != nil {
			return nil, newError(http.StatusUnprocessableEntity, "repo_token_invalid", "仓库凭据校验失败: "+perr.Error())
		}
		tokenVerified = true
		out["token_verified"] = true
	} else {
		out["token_verified"] = false
		out["token_note"] = "vcs 客户端不支持凭据校验，跳过（未验证）"
	}
	// MISON-45：受信转正。repo 行只有经管理员核验才配作为 CI 证据回读与验收门分级
	// 的可信源；PR 登记时 agent 自建的行默认未受信。转正条件三条缺一不可：
	//   - token 校验通过（上面 Ping 成功；不支持 Pinger 的客户端不算验过）；
	//   - 该行已绑定托管凭据（`auth_secret_id` 只由部署/管理员写入——代码里没有任何
	//     能写它的入口，agent 自建行恒为 NULL）。缺这条，管理员对匿名可达的公共仓库
	//     一次 Ping 成功就会把 agent 挑好的 host 转正成证据源；
	//   - 调用者过 gate.trust_config 授权（仅 workspace owner/admin 的真人，与
	//     MISON-39 信任根同口径）。MISON-48 后整口已是 integration.manage（user-only
	//     + owner/admin），这条属于第二道闸：授信动作单独点名，不靠入口 verb 隐含成立。
	trusted := repo.EvidenceTrusted
	trustPromoted := false
	hasCreds := repo.AuthSecretID != nil && strings.TrimSpace(*repo.AuthSecretID) != ""
	// 授权结果单独算出来：note 要说清"卡在哪一半"。否则 member 会被提示"绑个凭据
	// 再 verify 就行"，而它绑了凭据也转正不了——授权这关本来就过不去。
	canGrant := !trusted && s.authorize(ctx, sub, authz.VerbGateTrust, "repo", repo.ID) == nil
	if tokenVerified && !trusted && hasCreds && canGrant {
		updated, uerr := q.SetRepoEvidenceTrusted(ctx, sqlc.SetRepoEvidenceTrustedParams{
			WorkspaceID: wsID, ID: repo.ID, EvidenceTrusted: true,
		})
		if uerr != nil {
			return nil, newError(httpStatusInternal, "set_repo_trust", uerr.Error())
		}
		trusted = updated.EvidenceTrusted
		trustPromoted = true
	}
	out["evidence_trusted"] = trusted
	out["trust_promoted"] = trustPromoted
	out["repo_has_credentials"] = hasCreds
	if !trusted {
		note, why := trustHint(tokenVerified, hasCreds, canGrant)
		if note != "" {
			out["trust_note"] = note
			out["trust_blocker"] = why
		}
	}
	secretID, plaintext, err := s.ensureWebhookSecret(ctx, wsID, repo.ID)
	if err != nil {
		return nil, err
	}
	kinds := []string{"pipeline", "merge_request", "push"}
	// 验签配置跟托管侧真实投递协议对齐：GitLab/自拟契约用 hmac-sha256；
	// Gitee 用其官方 WebHook 签名（processInbound 按 sign_algo 分支，管道同一条）。
	signAlgo, headerName := "hmac-sha256", "x-superade-signature"
	if repo.HostKind == "gitee" {
		signAlgo, headerName = vcs.GiteeSignAlgo, "X-Gitee-Token"
	}
	if _, err := q.UpsertRepoWebhook(ctx, sqlc.UpsertRepoWebhookParams{
		ID: ids.New(), RepoID: repo.ID, EventKinds: kinds, SecretRef: &secretID,
		SignAlgo: signAlgo, HeaderName: headerName,
	}); err != nil {
		return nil, newError(httpStatusInternal, "upsert_repo_webhook", err.Error())
	}
	hook := map[string]any{"configured": false, "sign_algo": signAlgo}
	switch {
	case s.webhookBaseURL == "":
		hook["reason"] = "webhook_base_url_not_configured"
	default:
		if pro, ok := s.vcs.(vcs.WebhookProvisioner); !ok {
			hook["reason"] = "vcs_client_without_webhook_support"
		} else {
			hookURL := strings.TrimRight(s.webhookBaseURL, "/") + "/api/v1/repos/" + repo.ID + "/webhook"
			if perr := pro.EnsureWebhook(ctx, ref, hookURL, plaintext); perr != nil {
				return nil, newError(http.StatusUnprocessableEntity, "webhook_setup_failed",
					"代码托管侧 webhook 创建失败: "+perr.Error())
			}
			hook["configured"] = true
			hook["url"] = hookURL
		}
	}
	out["webhook"] = hook
	s.auditInboundBestEffort(ctx, wsID, repo.HostKind, repo.ID, "repo.verify",
		map[string]any{"webhook_configured": hook["configured"],
			"evidence_trusted": trusted, "evidence_trust_promoted": trustPromoted})
	return out, nil
}

// trustHint 说明"这次 verify 为什么没把 repo 转正为受信证据源"，并给出可执行的下一步。
// 三条件各自缺哪一条就说什么，别把做不到的动作提示给调用者（member 被告知"绑凭据再
// verify 就行"是误导——它的授权本来就不过）。返回 ("", "") 表示无需说明。
func trustHint(tokenVerified, hasCreds, canGrant bool) (note, blocker string) {
	switch {
	case !tokenVerified:
		return "未完成凭据校验（vcs 客户端不支持 Ping），因此不转正受信源；" +
			"GitLab/Gitee 适配器支持校验（MISON-45）", "token_unverified"
	case !canGrant:
		return "转正受信需 workspace owner/admin 的用户身份（gate.trust_config），" +
			"当前调用者不具备；本次仅完成 webhook 配置（MISON-45）", "actor_not_admin_user"
	case !hasCreds:
		return "token 已验证且调用者有权，但该 repo 未绑定托管凭据（auth_secret_id 由部署侧写入，" +
			"代码无写入口）；先绑定凭据再 verify 即可转正（MISON-45）", "no_credentials"
	default:
		return "", ""
	}
}

// ensureWebhookSecret 幂等生成仓库回调密钥：已有 webhook.secret_ref 时解出复用，
// 否则随机 32 字节并信封落库。返回 (secret 行 id, 明文, error)。
func (s *Service) ensureWebhookSecret(ctx context.Context, wsID, repoID string) (string, string, error) {
	if s.secrets == nil {
		return "", "", newError(httpStatusInternal, "secret_box_missing", "密钥服务未装配")
	}
	q := s.q()
	if hook, err := q.GetRepoWebhookByRepo(ctx, repoID); err == nil && hook.SecretRef != nil && *hook.SecretRef != "" {
		pt, oerr := s.secrets.Open(ctx, q, *hook.SecretRef)
		if oerr != nil {
			return "", "", newError(httpStatusInternal, "open_webhook_secret", oerr.Error())
		}
		return *hook.SecretRef, string(pt), nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", newError(httpStatusInternal, "gen_secret", err.Error())
	}
	id, err := s.secrets.Seal(ctx, q, wsID, "webhook:"+repoID, raw)
	if err != nil {
		return "", "", newError(httpStatusInternal, "seal_secret", err.Error())
	}
	return id, string(raw), nil
}

// PRDiff 读 PR 的文件级 diff（Web"看 diff"）。客户端未实现 DiffProvider 时
// 显式报 capability_missing，让 UI 降级为外链而不是假装拿到空 diff。
func (s *Service) PRDiff(ctx context.Context, sub authz.Subject, prID string) ([]vcs.DiffFile, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "pr", prID); err != nil {
		return nil, err
	}
	pr, err := s.q().GetPRRef(ctx, sqlc.GetPRRefParams{WorkspaceID: wsID, ID: prID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("pr", prID)
		}
		return nil, newError(httpStatusInternal, "get_pr", err.Error())
	}
	// MISON-14：PR diff 属代码内容读，归属 run 时沿 run→issue→project 收紧。
	if pr.RunID != nil {
		if run, rerr := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *pr.RunID}); rerr == nil {
			if gerr := guardRun(ctx, s.q(), wsID, sub, run); gerr != nil {
				return nil, gerr
			}
		}
	}
	repo, err := s.q().GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: pr.RepoID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("repo", pr.RepoID)
		}
		return nil, newError(httpStatusInternal, "get_repo", err.Error())
	}
	ref, err := s.vcsRefFor(ctx, s.q(), repo)
	if err != nil {
		return nil, err
	}
	dp, ok := s.vcs.(vcs.DiffProvider)
	if !ok {
		return nil, newError(http.StatusNotImplemented, "capability_missing", "vcs 客户端不支持 diff 读取，请用 PR 外链")
	}
	files, err := dp.MergeRequestDiff(ctx, ref, pr.Number)
	if err != nil {
		if errors.Is(err, vcs.ErrUnauthorized) {
			return nil, newError(http.StatusUnprocessableEntity, "repo_token_invalid", "仓库凭据不可用")
		}
		if errors.Is(err, vcs.ErrMergeRequestNotFound) {
			return nil, errNotFound("pr", prID)
		}
		return nil, newError(httpStatusInternal, "pr_diff", err.Error())
	}
	return files, nil
}
