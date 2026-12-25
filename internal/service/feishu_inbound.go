package service

// MISON-35（M3-E）：飞书入站 —— 出站长连接事件 -> 入站三要件 -> 建 issue。
//
// 结构分工：
//   - internal/integration/feishu 只做协议（WS 封套 / 事件规范化 / 自检 REST），
//     不认识数据库；
//   - 本文件把规范化后的事件接进入站三要件：(a) 验签要件由长连接的传输层认证
//     承担（wss + 应用凭据 bootstrap），并叠加 app_id 交叉校验；(b) allowlist 与
//     (c) 身份映射与 HTTP 回调走同一段检查（applyInboundChecks），未绑定身份
//     一律挂 pending_claim，绑定前绝不建单；
//   - 「群消息 -> issue」最小映射：integration.config.chat_bindings 定义
//     chat_id -> project；已绑定群内 @机器人 的文本消息建 issue（source='im'、
//     originator_user_id = 身份映射命中的空间用户、标题取首行、正文取全文），
//     并在同一事务落 channel_binding(direction='in', thread_id=message_id)。
//     卡片/审批回推归 M3-F。
//
// 可靠性关键决定（独立评审 P0 修复后定稿）：去重行的落库与建单事务原子。
// HTTP 入口没有业务事务，事件声明先记（终态语义）；WS 入口如果也先 ACK+去重、
// 后建单，进程重启/DB 抖动会把「已 ACK（飞书不再重投）」的事件永久吞掉——
// 链上写着 accepted、单却没有。这里因此把 event_id 去重放进建单事务：
// 失败即整体回滚，客户端对失败帧回 500 ACK 触发飞书重投，重投再走同一条路。
// 跨副本并发安全由唯一键保证：两条同事件并发，后者 InsertEventDedup 撞唯一
// 约束 → duplicate，不会重复建单。
//
// config JSON 约定（本 issue 自拟，非飞书协议）：
//
//	{"app_id":"cli_x",
//	 "bot_open_id":"ou_x", "bot_name":"…",          // verify 成功后回写
//	 "chat_bindings":[{"chat_id":"oc_x","project_id":"p1"}],
//	 "event_kinds":["im.message.receive_v1"],       // 缺省即此（allowlist）
//	 "allow_all_events":false}
//
// 幂等双保险：dedup 行与建单同事务（同 event_id）；channel_binding 部分唯一
// 索引（0015，(chat_id, thread_id=message_id)）兜底不同 event_id 重推同消息。
// 同消息重放绝不重复建单。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/store/sqlc"
)

// feishuEventIssueKind 是唯一参与建单映射的事件类型（SPEC-P1-04 §一：飞书走
// 出站长连接；回推归 M3-F）。
const feishuEventIssueKind = "im.message.receive_v1"

const (
	feishuMaxChatBindings = 50
	feishuMaxEventKinds   = 16
	feishuIDMaxLen        = 64
	feishuIssueTitleRunes = 120
	feishuTextMaxRunes    = 8192 // 正文入库上限（群消息远小于此；超限截断，防大帧灌库）
)

// 编译期钉住：Service 实现长连接组件依赖的最小接口（改签名必须两侧同步）。
var _ feishu.Source = (*Service)(nil)

// feishuChatBinding 是一条 chat_id -> project 绑定（project 空 = 空间默认无项目）。
type feishuChatBinding struct {
	ChatID    string `json:"chat_id"`
	ProjectID string `json:"project_id"`
}

// feishuConfig 是 integration.config（provider=feishu）的解析结果。
type feishuConfig struct {
	AppID        string              `json:"app_id"`
	BotOpenID    string              `json:"bot_open_id"`
	BotName      string              `json:"bot_name"`
	ChatBindings []feishuChatBinding `json:"chat_bindings"`
	EventKinds   []string            `json:"event_kinds"`
	AllowAll     bool                `json:"allow_all_events"`
}

func parseFeishuConfig(raw []byte) (feishuConfig, error) {
	var c feishuConfig
	if len(raw) == 0 {
		return c, nil
	}
	// 未知键忽略（向前兼容）；类型错即报错——配置面只由管理员写入，宁可显式失败。
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, errInvalid("integration_config_corrupt", "集成配置不是合法 JSON 对象")
	}
	return c, nil
}

func (c feishuConfig) projectFor(chatID string) (string, bool) {
	for _, b := range c.ChatBindings {
		if b.ChatID == chatID {
			return b.ProjectID, true
		}
	}
	return "", false
}

// ---- feishu.Source 实现（Supervisor/Client 的 service 侧） ----

// ActiveFeishuIntegrations 列出已验证集成的连接参数。AppSecret 明文只在此过境：
// 不写日志、不进错误。缺 app_id/secret 的残行跳过（配置不完整不能起连接，
// 下一轮 verify 通过后自然纳入）。
func (s *Service) ActiveFeishuIntegrations(ctx context.Context) ([]feishu.IntegrationCreds, error) {
	rows, err := s.q().ListActiveIntegrationsByProvider(ctx, "feishu")
	if err != nil {
		return nil, newError(httpStatusInternal, "list_feishu_integrations", err.Error())
	}
	out := make([]feishu.IntegrationCreds, 0, len(rows))
	for _, it := range rows {
		cfg, cerr := parseFeishuConfig(it.Config)
		if cerr != nil || cfg.AppID == "" {
			s.logf("feishu integration %s: config incomplete, skipped", it.ID)
			continue
		}
		if it.SecretRef == nil || *it.SecretRef == "" || s.secrets == nil {
			s.logf("feishu integration %s: app secret missing, skipped", it.ID)
			continue
		}
		pt, oerr := s.secrets.Open(ctx, s.q(), *it.SecretRef)
		if oerr != nil {
			// 只报"不可解出"，不带密文细节。
			s.logf("feishu integration %s: app secret unreadable, skipped", it.ID)
			continue
		}
		out = append(out, feishu.IntegrationCreds{
			ID: it.ID, WorkspaceID: it.WorkspaceID,
			AppID: cfg.AppID, AppSecret: string(pt), BaseURL: s.feishuAPIBase(),
		})
	}
	return out, nil
}

func (s *Service) feishuAPIBase() string {
	if s.feishuBaseURL != "" {
		return s.feishuBaseURL
	}
	return feishu.DefaultBaseURL
}

// IngestFeishuEvent 是一条长连接事件的入站入口：allowlist/身份与 HTTP 回调共用
// 一段检查；建单路径的去重与业务写同事务（见文件头决定）。返回结果的 Verdict
// ∈ accept|duplicate|dropped|pending_claim|reject|error，IssueID 非空表示本次建单。
// error 非空表示系统故障——客户端应对该帧回 500 ACK 让飞书重投。
func (s *Service) IngestFeishuEvent(ctx context.Context, integrationID string, ev feishu.Event) (feishu.IngestResult, error) {
	it, err := s.q().GetIntegrationByID(ctx, integrationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.feishuReject(ctx, "", integrationID, "integration_gone"), nil
	}
	if err != nil {
		return feishu.IngestResult{Verdict: "error"}, newError(httpStatusInternal, "get_integration", err.Error())
	}
	if it.Provider != "feishu" {
		return s.feishuReject(ctx, it.WorkspaceID, it.ID, "provider_mismatch"), nil
	}
	fcfg, _ := parseFeishuConfig(it.Config)
	// 身份交叉校验：帧带 app_id 时必须与本集成配置一致——长连接证明的是"这条
	// 通道属于该应用"，还要证明"这帧来自该应用"，否则同通道混淆应用的事件会被
	// 当作本空间的可信入站。
	if ev.AppID != "" && fcfg.AppID != "" && ev.AppID != fcfg.AppID {
		return s.feishuReject(ctx, it.WorkspaceID, it.ID, "app_id_mismatch"), nil
	}
	allow, kinds := integrationAllowlist(it.Config, "feishu")
	cfg := webhookConfig{
		WorkspaceID: it.WorkspaceID, Provider: "feishu", Target: it.ID,
		SignAlgo: it.SignAlgo, HeaderName: it.HeaderName,
		SecretRef: derefStr(it.SecretRef), EventKinds: kinds, AllowAny: allow,
	}
	// 人类身份映射只对真人发送者成立：机器人/应用主体走 machine（不建单、
	// 更不进认领队列——bot 的 open_id 不是可认领的人）。
	ext := ev.Sender.ExternalUserKey()
	if ev.Sender.SenderType == "app" || ev.Sender.SenderType == "bot" {
		ext = ""
	}
	gev := inboundEvent{Event: ev.EventType, ExternalUserID: ext}
	eventID := feishuDedupKey(ev)

	// 先查去重（是否已消费过）；真正的去重落库在建单事务内。
	if _, derr := s.q().EventDedupExists(ctx, sqlc.EventDedupExistsParams{
		WorkspaceID: cfg.WorkspaceID, Provider: cfg.Provider, ExternalEventID: eventID,
	}); derr == nil {
		return s.feishuResult(ctx, "duplicate", ""), nil
	} else if !errors.Is(derr, pgx.ErrNoRows) {
		return feishu.IngestResult{Verdict: "error"}, newError(httpStatusInternal, "event_dedup_exists", derr.Error())
	}

	verdict, ident, gerr := s.applyInboundChecks(ctx, cfg, eventID, gev, inboundIdentity{State: "machine"})
	if gerr != nil {
		s.metrics.ObserveInbound("feishu", "error")
		return feishu.IngestResult{Verdict: "error"}, gerr
	}
	label := InboundVerdictLabel(*verdict)
	if label != "accept" {
		return s.feishuResult(ctx, label, ""), nil
	}
	if ev.EventType != feishuEventIssueKind {
		// 过了 allowlist/身份但不参与建单映射：接受即留痕。
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.accept", map[string]any{
			"event": ev.EventType, "event_id": eventID, "identity": ident.State,
		})
		return s.feishuResult(ctx, "accept", ""), nil
	}
	// 内容级判定（机器人自发/群未绑定/未@/非文本/身份非 bound）：终态丢弃，
	// 记脊柱并落去重行（防飞书对同一事件无限重推）。
	if reason := imDropReason(it, fcfg, ev, ident); reason != "" {
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.dropped", map[string]any{
			"event": ev.EventType, "event_id": eventID, "reason": reason,
		})
		s.markDedupTerminal(ctx, cfg.WorkspaceID, eventID)
		return s.feishuResult(ctx, "dropped", ""), nil
	}
	sub, serr := s.memberSubject(ctx, s.q(), cfg.WorkspaceID, ident.UserID)
	if serr != nil {
		// 成员关系已失效属终态（人移出空间）：丢弃留痕；其余按系统错误上抛。
		if e, ok := serr.(*Error); ok && e.Status < 500 {
			s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.dropped", map[string]any{
				"event": ev.EventType, "event_id": eventID, "reason": "member_gone",
			})
			s.markDedupTerminal(ctx, cfg.WorkspaceID, eventID)
			return s.feishuResult(ctx, "dropped", ""), nil
		}
		s.metrics.ObserveInbound("feishu", "error")
		return feishu.IngestResult{Verdict: "error"}, serr
	}
	if err := s.authorize(ctx, sub, "create", "issue", ""); err != nil {
		// 建单权限按映射用户真实角色判定（readonly 等不得经群消息建单）：终态丢弃。
		s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.dropped", map[string]any{
			"event": ev.EventType, "event_id": eventID, "reason": "creator_not_allowed",
		})
		s.markDedupTerminal(ctx, cfg.WorkspaceID, eventID)
		return s.feishuResult(ctx, "dropped", ""), nil
	}
	in := CreateIssueInput{
		ProjectID:   imBoundProject(fcfg, ev),
		Title:       imIssueTitle(ev.Message.Text),
		Description: imIssueDescription(ev.Message),
	}
	var issueID string
	var duplicatedID string
	dedupRaced := false
	txErr := s.wsTx(ctx, cfg.WorkspaceID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, derr := q.InsertEventDedup(ctx, sqlc.InsertEventDedupParams{
			ID: ids.New(), WorkspaceID: cfg.WorkspaceID, Provider: "feishu", ExternalEventID: eventID,
		}); derr != nil {
			if isUniqueViolation(derr) {
				dedupRaced = true // 并发双投：对方已消费，本次回滚
				return errIngestRollback
			}
			if !errors.Is(derr, pgx.ErrNoRows) {
				return newError(httpStatusInternal, "insert_dedup", derr.Error())
			}
		}
		if b, berr := q.GetChannelBindingByMessage(ctx, sqlc.GetChannelBindingByMessageParams{
			WorkspaceID: cfg.WorkspaceID, Provider: "feishu",
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID),
		}); berr == nil {
			// 不同 event_id 重推同消息：去重行照常提交（事件已消费），单不重建。
			duplicatedID = b.IssueID
			return nil
		} else if !errors.Is(berr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_channel_binding", berr.Error())
		}
		iss, cerr := s.createIssueInTx(ctx, tx, q, cfg.WorkspaceID, sub, in, "todo", "ci", "im")
		if cerr != nil {
			return cerr
		}
		bind, berr := q.InsertChannelBinding(ctx, sqlc.InsertChannelBindingParams{
			ID: ids.New(), WorkspaceID: cfg.WorkspaceID, Provider: "feishu", IssueID: iss.ID,
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID), Direction: "in",
		})
		if berr != nil {
			if isUniqueViolation(berr) {
				// 并发双推（唯一索引兜底）：整个事务回滚，重投侧看 duplicate。
				return errIngestRollback
			}
			return newError(httpStatusInternal, "insert_channel_binding", berr.Error())
		}
		if _, aerr := s.appendAudit(ctx, tx, cfg.WorkspaceID, sub,
			"inbound.im_issue", "channel_binding", bind.ID, "", "",
			map[string]any{
				"event_id": eventID, "chat_id": ev.Message.ChatID,
				"message_id": ev.Message.MessageID, "issue_id": iss.ID,
			}); aerr != nil {
			return aerr
		}
		issueID = iss.ID
		return nil
	})
	if errors.Is(txErr, errIngestRollback) {
		if dedupRaced {
			return s.feishuResult(ctx, "duplicate", ""), nil
		}
		// 绑定唯一键竞争（并发同消息双推）：回查原单。
		if b, berr := s.q().GetChannelBindingByMessage(ctx, sqlc.GetChannelBindingByMessageParams{
			WorkspaceID: cfg.WorkspaceID, Provider: "feishu",
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID),
		}); berr == nil {
			return s.feishuResult(ctx, "duplicate", b.IssueID), nil
		}
		return s.feishuResult(ctx, "duplicate", ""), nil
	}
	if txErr != nil {
		// 业务性拒绝（项目对本人不可见/项目已删等 4xx）：终态丢弃并消费事件；
		// 5xx 系统错误：不落去重，回 500 ACK 让飞书重投（事件不丢）。
		if e, ok := txErr.(*Error); ok && e.Status < 500 {
			s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.dropped", map[string]any{
				"event": ev.EventType, "event_id": eventID, "reason": "project_not_visible",
			})
			s.markDedupTerminal(ctx, cfg.WorkspaceID, eventID)
			return s.feishuResult(ctx, "dropped", ""), nil
		}
		s.metrics.ObserveInbound("feishu", "error")
		return feishu.IngestResult{Verdict: "error"}, txErr
	}
	if duplicatedID != "" {
		return s.feishuResult(ctx, "duplicate", duplicatedID), nil
	}
	// 建单事务已提交：接受留痕此刻才写（链上 accepted 与业务发生严格同向）。
	s.auditInboundBestEffort(ctx, cfg.WorkspaceID, "feishu", it.ID, "inbound.accept", map[string]any{
		"event": ev.EventType, "event_id": eventID, "identity": "bound", "issue_id": issueID,
	})
	return s.feishuResult(ctx, "accept", issueID), nil
}

// errIngestRollback 是事务内部的回滚信号（dedup 竞争 / 绑定竞争）。
var errIngestRollback = errors.New("service: ingest rollback")

func (s *Service) feishuReject(ctx context.Context, wsID, target, code string) feishu.IngestResult {
	if wsID != "" {
		s.auditInboundBestEffort(ctx, wsID, "feishu", target, "inbound.reject", map[string]any{"reason": code})
	}
	s.metrics.ObserveInbound("feishu", "reject")
	return feishu.IngestResult{Verdict: "reject"}
}

func (s *Service) feishuResult(ctx context.Context, verdict, issueID string) feishu.IngestResult {
	s.metrics.ObserveInbound("feishu", verdict)
	return feishu.IngestResult{Verdict: verdict, IssueID: issueID}
}

// markDedupTerminal 终态丢弃时落去重行（冲突忽略、失败只日志——事件语义上
// 已消费，最坏情况是重投再走一遍丢弃路径，多一条脊柱记录，无状态破坏）。
func (s *Service) markDedupTerminal(ctx context.Context, wsID, eventID string) {
	if _, err := s.q().InsertEventDedup(ctx, sqlc.InsertEventDedupParams{
		ID: ids.New(), WorkspaceID: wsID, Provider: "feishu", ExternalEventID: eventID,
	}); err != nil && !isUniqueViolation(err) && !errors.Is(err, pgx.ErrNoRows) {
		s.logf("feishu mark dedup failed (ws=%s): %v", wsID, err)
	}
}

// imDropReason 返回建单映射前的终态丢弃原因（空串 = 可继续建单）。
func imDropReason(it sqlc.Integration, fcfg feishuConfig, ev feishu.Event, ident inboundIdentity) string {
	switch {
	case ev.Sender.SenderType == "app" || ev.Sender.SenderType == "bot":
		// 机器人自己发的消息不建单（防回推链路自激循环）。
		return "sender_is_bot"
	case ev.Message.ChatType != "group":
		return "chat_not_group"
	case !func() bool { _, ok := fcfg.projectFor(ev.Message.ChatID); return ok }():
		return "chat_not_bound"
	case !ev.Message.BotMentioned(fcfg.BotOpenID):
		return "bot_not_mentioned"
	case ev.Message.Type != "text" || strings.TrimSpace(ev.Message.Text) == "":
		return "unsupported_content"
	case ev.Message.ChatID == "" || ev.Message.MessageID == "":
		return "missing_message_ref"
	case ident.State != "bound" || ident.UserID == "":
		// 真人建单前提：身份已 bound（machine 绝不建单）。
		return "identity_unbound"
	}
	return ""
}

func imBoundProject(fcfg feishuConfig, ev feishu.Event) string {
	p, _ := fcfg.projectFor(ev.Message.ChatID)
	return p
}

// memberSubject 依据 membership 构造「以该空间用户名义」的动作主体（建单权限、
// 项目可见性都按本人角色真实判定，不为 IM 路径开后门）。
func (s *Service) memberSubject(ctx context.Context, q *sqlc.Queries, wsID, userID string) (authz.Subject, error) {
	m, err := q.GetMembership(ctx, sqlc.GetMembershipParams{WorkspaceID: wsID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return authz.Subject{}, errForbidden("member_gone", "映射到的用户已不是本空间成员")
		}
		return authz.Subject{}, newError(httpStatusInternal, "get_membership", err.Error())
	}
	return authz.Subject{
		ActorType:    "user",
		ActorID:      userID,
		WorkspaceID:  wsID,
		ExplicitRole: m.Role,
		IsAdmin:      m.Role == "owner" || m.Role == "admin",
		IsOwner:      m.Role == "owner",
	}, nil
}

// feishuDedupKey 取事件去重键：event_id 优先，回落 message_id，最后 hash raw。
func feishuDedupKey(ev feishu.Event) string {
	if id := strings.TrimSpace(ev.EventID); id != "" {
		return id
	}
	if id := strings.TrimSpace(ev.Message.MessageID); id != "" {
		return "msg:" + id
	}
	sum := sha256.Sum256(ev.Raw)
	return hex.EncodeToString(sum[:])[:32]
}

// imIssueTitle 取首行为标题（rune 安全截断），空回落固定文案。
func imIssueTitle(text string) string {
	first := text
	if i := strings.IndexAny(first, "\r\n"); i >= 0 {
		first = first[:i]
	}
	first = strings.TrimSpace(first)
	if r := []rune(first); len(r) > feishuIssueTitleRunes {
		first = string(r[:feishuIssueTitleRunes])
	}
	if first == "" {
		first = "来自飞书群的消息"
	}
	return first
}

// imIssueDescription 保留消息全文（上限截断）并附来源脚注（人可从单回溯群消息）。
func imIssueDescription(m feishu.Message) string {
	text := m.Text
	if r := []rune(text); len(r) > feishuTextMaxRunes {
		text = string(r[:feishuTextMaxRunes]) + "…"
	}
	return strings.TrimSpace(text) +
		"\n\n—— 来自飞书群聊 " + truncateRunes(m.ChatID, 80) + "（消息 " + truncateRunes(m.MessageID, 80) + "）"
}
