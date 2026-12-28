// Package service 是用例编排层（SPEC-P1-04 §3）：把 domain 状态机、审计事件脊柱、
// 多租户边界与 sqlc 持久层粘在一起。所有写操作遵循同一条规矩：
//
//	锁 workspace 链头 → 业务写 → 同事务 append 审计 → 提交
//
// 因此不存在"改了业务没留痕"或"留了痕但业务回滚"的中间态；链头 FOR UPDATE
// 同时把同一 workspace 的写入串行化，保证 seq 连续、无空洞。
package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

// 默认租约参数（SPEC-P1-03 §7：TTL 45s、续租 20s）。
const (
	defaultLeaseTTL = 45 * time.Second
	maxLeaseTTL     = 10 * time.Minute
)

// DefaultCancelAckWindow 是取消 ack 的兜底窗口（MISON-51，SPEC-P1-03 §3）：
// 进入 cancelling 后没有 live 租约、又超过该窗口仍没等到 daemon 回执的 run，
// 按原始取消意图收口成 cancelled。取值放宽于租约 TTL（45s~10m 上限）：
// 窗口内迟到的有效 ack 仍是第一优先（fenceEpochOnly 允许过期租约的 ack 落真结论），
// 扫尾只在"持有者已不可能/不再会回执"的窄缝里兜底，不抢有效确认。
const DefaultCancelAckWindow = 30 * time.Minute

// Service 持有依赖；零值不可用，请用 New。
type Service struct {
	pool     *pgxpool.Pool
	chain    *audit.Appender
	gate     authz.Gate
	verify   EvidenceVerifier
	leaseTTL time.Duration
	now      func() time.Time
	// VCS 是证据核验/合并门的代码托管客户端；nil 时 ci_mode=ci 一律 ci_source_unavailable。
	vcs       vcs.Client
	vcsTokens RepoTokenSource
	// steer 是 WS 层注入的 steer 路由；nil 时保留 live_note 既有语义。
	steer SteerRouter
	// ctrl 是 WS 层注入的取消/打断控制帧路由（MISON-41）；nil 时只落库不投递
	// （重连补投与租约过期兜底仍在）。
	ctrl RunControlRouter
	// secrets 是入站回调密钥的信封存取（MISON-12）；nil 时 verify/inbound 显式报缺装配。
	secrets SecretBox
	// webhookBaseURL 是入站回调的对外基址（SUPERADE_WEBHOOK_BASE_URL）；空 = 不自动配 hook。
	webhookBaseURL string
	log            *log.Logger
	// metrics 是 M5-E 可观测地基的指标集；nil 时全部观察点零成本跳过。
	metrics *observability.Metrics
	// modelHosts 是 MISON-23 的供应商 base_url allowlist；空 = 用默认清单。
	modelHosts []string
	// feishuBaseURL 是飞书开放平台域名（MISON-35）；空 = feishu.DefaultBaseURL。
	feishuBaseURL string
	// feishuCoalesce 是飞书回推的合并窗口（MISON-36）：同 (目标, issue) 窗口内的
	// 事件并成一条消息防刷屏；零值在 New 落默认 15s。
	feishuCoalesce time.Duration
	// gateWindow 是 ADR-019 验收门降级窗口（MISON-39）：关键路径评审请求超时无结论
	// 允许实现 agent 降级合并的计时长度；零值在 New 落默认 60m。
	gateWindow time.Duration
	// cancelAckWindow 是取消 ack 的兜底窗口（MISON-51）：进入 cancelling 后无 live
	// 租约且超过该窗口的 run，由 RecoverExpiredLeases 按原始意图收口成 cancelled；
	// 零值在 New 落默认 30m。
	cancelAckWindow time.Duration
}

// Options 是可选依赖；缺省即安全默认（证据核验默认拒绝、租约 45s）。
type Options struct {
	Gate     authz.Gate
	Verifier EvidenceVerifier
	LeaseTTL time.Duration
	Now      func() time.Time
	// VCS 非空时，默认 verifier 会回读该 SHA 的 CI 结论；同时合并门会调 VCS 合并 MR。
	VCS vcs.Client
	// VCSTokens 解析仓库访问凭据（secret 信封解密）；nil 则匿名访问。
	VCSTokens RepoTokenSource
	// Steer 是 WS 层注入的 steer 路由（能力协商 + 在线投递）；nil 时不做能力协商。
	Steer SteerRouter
	// RunControl 是 WS 层注入的取消/打断控制帧路由（MISON-41）；nil 时只落库不投递。
	RunControl RunControlRouter
	// Secrets 为入站回调提供信封密钥存取（MISON-12）；nil 时回调/verify 报缺装配。
	Secrets SecretBox
	// WebhookBaseURL 是回调对外基址；空时 verify 只落库、不自动配托管侧 hook。
	WebhookBaseURL string
	// Log 承接"必须看得见"的降级日志（如入站审计失败）；nil 用默认 logger。
	Log *log.Logger
	// Metrics 接 Prometheus 指标（run 迁移/trigger_outcome/租约回收）；nil 不采集。
	Metrics *observability.Metrics
	// ModelProviderHosts 覆盖 BYO 供应商 base_url 的域名 allowlist（MISON-23）；
	// 空 = 内置默认清单。自托管端点由部署方显式加白，不默认放开任意 https 主机。
	ModelProviderHosts []string
	// FeishuBaseURL 指定飞书开放平台域名（MISON-35，Lark 国际版部署用）；
	// 空 = https://open.feishu.cn。仅部署级配置，绝不由请求输入决定。
	FeishuBaseURL string
	// FeishuCoalesceWindow 覆盖飞书回推的合并窗口（MISON-36）；零值 = 15s。
	// 测试注入小值以确定性驱动"窗口内并条"，生产默认不改。
	FeishuCoalesceWindow time.Duration
	// GateDowngradeWindow 覆盖 ADR-019 验收门降级窗口（MISON-39）；零值 = 60m。
	// 测试注入小值以确定性驱动"超时降级留痕"，生产默认不改。
	GateDowngradeWindow time.Duration
	// CancelAckWindow 覆盖取消 ack 兜底窗口（MISON-51）；零值 = 30m。
	// 测试注入小值以确定性驱动"无租约的 cancelling 超窗收口"，生产默认不改。
	CancelAckWindow time.Duration
}

// New 组装服务。pool 与 chain 必需：没有链密钥就写不出可验证的事件脊柱，
// 宁可拒绝启动，也不用默认密钥假装审计过。密钥来源见 keystore（SUPERADE_KEY_CHAIN）。
func New(pool *pgxpool.Pool, chain *audit.Appender, opts Options) (*Service, error) {
	if pool == nil {
		return nil, errors.New("service: nil pool")
	}
	if chain == nil || chain.Key == nil {
		return nil, errors.New("service: nil audit appender (chain key required)")
	}
	s := &Service{
		pool:            pool,
		chain:           chain,
		gate:            opts.Gate,
		verify:          opts.Verifier,
		leaseTTL:        opts.LeaseTTL,
		now:             opts.Now,
		vcs:             opts.VCS,
		vcsTokens:       opts.VCSTokens,
		steer:           opts.Steer,
		ctrl:            opts.RunControl,
		secrets:         opts.Secrets,
		webhookBaseURL:  opts.WebhookBaseURL,
		log:             opts.Log,
		metrics:         opts.Metrics,
		modelHosts:      opts.ModelProviderHosts,
		feishuBaseURL:   opts.FeishuBaseURL,
		feishuCoalesce:  opts.FeishuCoalesceWindow,
		gateWindow:      opts.GateDowngradeWindow,
		cancelAckWindow: opts.CancelAckWindow,
	}
	if s.feishuCoalesce <= 0 {
		s.feishuCoalesce = defaultFeishuCoalesceWindow
	}
	if s.gateWindow <= 0 {
		s.gateWindow = GateDowngradeWindowDefault
	}
	if s.cancelAckWindow <= 0 {
		s.cancelAckWindow = DefaultCancelAckWindow
	}
	if s.gate == nil {
		// 授权判定与 M4-C 同一套矩阵（authz.RBAC）：不在这里另立一套规则。
		s.gate = authz.RBAC{}
	}
	if s.verify == nil {
		// 默认 verifier 用装配好的 VCS 客户端做真实 CI 回读（未装配时显式拒绝）。
		// MISON-37：回读结算同时打 vcs_readback 指标（Gitee 回读失败告警面）。
		s.verify = DefaultVerifier{VCS: s.vcs, Tokens: s.vcsTokens, Metrics: s.metrics}
	}
	if s.leaseTTL <= 0 {
		s.leaseTTL = defaultLeaseTTL
	}
	if s.leaseTTL > maxLeaseTTL {
		s.leaseTTL = maxLeaseTTL
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// tx 开一个事务并把业务写交给 fn；出错回滚，成功提交。
func (s *Service) tx(ctx context.Context, fn func(tx pgx.Tx, q *sqlc.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return newError(httpStatusInternal, "tx_begin", "开启事务失败: "+err.Error())
	}
	if err := fn(tx, sqlc.New(tx)); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return newError(httpStatusInternal, "tx_commit", "提交事务失败: "+err.Error())
	}
	return nil
}

// wsTx 在 tx 之上先锁住该 workspace 的审计链头：
// 既是链串行化的手段，也是同 workspace 写入的顺序锁（issue number 分配依赖它）。
func (s *Service) wsTx(ctx context.Context, ws string, fn func(tx pgx.Tx, q *sqlc.Queries) error) error {
	return s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if err := s.lockChain(ctx, tx, ws); err != nil {
			return err
		}
		return fn(tx, q)
	})
}

// lockChain 确保链头存在并加行锁。创世链头 last_hash 为 32 字节全零（SPEC-P1-02 §8）。
func (s *Service) lockChain(ctx context.Context, tx pgx.Tx, ws string) error {
	if ws == "" {
		return errUnauthenticated()
	}
	q := sqlc.New(tx)
	if _, err := q.EnsureChainHead(ctx, sqlc.EnsureChainHeadParams{
		WorkspaceID: ws, LastHash: make([]byte, sha256.Size),
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return newError(httpStatusInternal, "chain_head", "初始化审计链头失败: "+err.Error())
	}
	if _, err := q.LockChainHead(ctx, ws); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "chain_head", "审计链头缺失: "+ws)
		}
		return newError(httpStatusInternal, "chain_head", "锁定审计链头失败: "+err.Error())
	}
	return nil
}

// appendAudit 在同一事务里追加一条审计事件。sub 提供 actor，ws 提供链分区。
func (s *Service) appendAudit(
	ctx context.Context, tx pgx.Tx, ws string, sub authz.Subject,
	verb, objType, objID, runID, reason string, payload any,
) (int64, error) {
	if sub.ActorType == "" {
		return 0, errUnauthenticated()
	}
	ev, err := s.chain.Append(ctx, tx, audit.AppendInput{
		WorkspaceID: ws,
		ActorType:   sub.ActorType,
		ActorID:     sub.ActorID,
		Verb:        verb,
		ObjectType:  objType,
		ObjectID:    objID,
		RunID:       runID,
		Reason:      reason,
		Payload:     payload,
	})
	if err != nil {
		return 0, newError(httpStatusInternal, "append_audit", err.Error())
	}
	return ev.Seq, nil
}

// authorize 走授权入口；拒绝即 403，判定出错即 500（不静默放行）。
func (s *Service) authorize(ctx context.Context, sub authz.Subject, verb, objType, objID string) error {
	d, err := s.gate.Decide(ctx, sub, authz.Action{
		Verb: verb, ObjectType: objType, ObjectID: objID, WorkspaceID: sub.WorkspaceID,
	})
	if err != nil {
		return newError(httpStatusInternal, "authz", "授权判定失败: "+err.Error())
	}
	if !d.Allowed {
		return errForbidden("permission_denied", d.Reason)
	}
	return nil
}

// requireScope 校验调用者身份并返回 workspace。跨租户在这里就被挡掉：
// 后续所有查询都带 workspace_id，不依赖调用方传对参数。
func (s *Service) requireScope(sub authz.Subject) (string, error) {
	if sub.ActorType == "" || sub.ActorID == "" {
		return "", errUnauthenticated()
	}
	if sub.WorkspaceID == "" {
		return "", newError(http.StatusBadRequest, "workspace_required", "缺少 workspace 作用域")
	}
	return sub.WorkspaceID, nil
}

const httpStatusInternal = 500

// logf 是 service 层的错误出口（审计失败等"没做成但必须看得见"的场合）。
// 请求路径上的日志点优先用 observability.Logger(ctx)（request_id + source）。
func (s *Service) logf(format string, v ...any) {
	if s.log != nil {
		s.log.Printf(format, v...)
		return
	}
	log.Printf(format, v...)
}
