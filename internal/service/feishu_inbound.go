package service

// MISON-35（M3-E）：飞书入站 —— 出站长连接事件 -> 入站三要件管道 -> 建 issue。
//
// 结构分工：
//   - internal/integration/feishu 只做协议（WS 封套 / 事件规范化 / 自检 REST），
//     不认识数据库；
//   - 本文件把规范化后的事件接进 processInbound 同一条管道（applyInboundGate：
//     去重 -> allowlist -> 身份映射，未知事件/未绑定身份一律挂起或丢弃并记脊柱，
//     不为飞书旁路）；
//   - 「群消息 -> issue」最小映射：integration.config.chat_bindings 定义
//     chat_id -> project；已绑定群内 @机器人 的文本消息建 issue（source='im'、
//     originator_user_id = 身份映射命中的空间用户、标题/正文取消息文本），
//     并在同一事务落 channel_binding(direction='in', thread_id=message_id)。
//     卡片/审批回推归 M3-F。
//
// config JSON 约定（本 issue 自拟，非飞书协议）：
//
//	{"app_id":"cli_x",
//	 "bot_open_id":"ou_x", "bot_name":"…",          // verify 成功后回写
//	 "chat_bindings":[{"chat_id":"oc_x","project_id":"p1"}],
//	 "event_kinds":["im.message.receive_v1"],       // 缺省即此（allowlist）
//	 "allow_all_events":false}
//
// 幂等双保险：external_event_dedup 按 event_id 去重（重放同事件）；
// channel_binding 部分唯一索引（0015）按 (chat_id, thread_id=message_id) 兜底
// （飞书重连后以新 event_id 重推同消息的场景）。同消息重放绝不重复建 issue。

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

// 编译期钉住：Service 实现长连接组件依赖的最小接口（改签名必须两侧同步）。
var _ feishu.Source = (*Service)(nil)

const (
	feishuMaxChatBindings = 50
	feishuMaxEventKinds   = 16
	feishuIDMaxLen        = 64
	feishuIssueTitleRunes = 120
)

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

// IngestFeishuEvent 是一条长连接事件的入站入口：先过三要件管道（与 HTTP 回调
// 同一条），通过后执行「群消息 -> issue」最小映射。返回结果的 Verdict 与入站
// 指标同枚举；IssueID 非空表示本次真正建了单。
func (s *Service) IngestFeishuEvent(ctx context.Context, integrationID string, ev feishu.Event) (feishu.IngestResult, error) {
	it, err := s.q().GetIntegrationByID(ctx, integrationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return feishu.IngestResult{Verdict: "reject"}, errForbidden("integration_gone", "集成行已不存在")
	}
	if err != nil {
		return feishu.IngestResult{}, newError(httpStatusInternal, "get_integration", err.Error())
	}
	if it.Provider != "feishu" {
		return feishu.IngestResult{Verdict: "reject"}, errInvalid("provider_mismatch", "该集成不是 feishu")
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
	res, err := s.ingestFeishuEvent(ctx, cfg, it, ev, gev)
	if s.metrics != nil {
		s.metrics.ObserveInbound("feishu", res.Verdict)
	}
	return res, err
}

func (s *Service) ingestFeishuEvent(ctx context.Context, cfg webhookConfig, it sqlc.Integration, ev feishu.Event, gev inboundEvent) (feishu.IngestResult, error) {
	eventID := feishuDedupKey(ev)
	verdict, ident, gerr := s.applyInboundGate(ctx, cfg, eventID, gev)
	if gerr != nil {
		return feishu.IngestResult{Verdict: "error"}, gerr
	}
	label := InboundVerdictLabel(*verdict)
	out := feishu.IngestResult{Verdict: label}
	if label != "accept" || ev.EventType != feishuEventIssueKind {
		return out, nil
	}
	fcfg, cerr := parseFeishuConfig(it.Config)
	if cerr != nil {
		return out, nil // 已过 allowlist，配置坏不了事件记账，但不做映射。
	}
	// 映射判定（机器人自发/未绑定群/未 @/非文本）统一在 imMessageToIssue 里
	// 走 drop 路径记脊柱；真人建单前还须身份已 bound（userID 空即拒）。
	issueID, verdict2, derr := s.imMessageToIssue(ctx, it, fcfg, ev, ident.UserID)
	if derr != nil {
		return out, derr
	}
	out.Verdict = verdict2
	out.IssueID = issueID
	return out, nil
}

// imMessageToIssue 执行最小映射判定与建单事务。返回 (issueID, verdict∈
// accept|duplicate|dropped, error)。所有 drop 都写事件脊柱（谁在何时递了什么）。
func (s *Service) imMessageToIssue(ctx context.Context, it sqlc.Integration, fcfg feishuConfig, ev feishu.Event, userID string) (string, string, error) {
	wsID := it.WorkspaceID
	drop := func(reason string) (string, string, error) {
		s.auditInboundBestEffort(ctx, wsID, "feishu", it.ID, "inbound.dropped", map[string]any{
			"event": ev.EventType, "event_id": feishuDedupKey(ev), "reason": reason,
		})
		return "", "dropped", nil
	}
	// 机器人自己发的消息不建单（防回推链路自激循环）。
	if ev.Sender.SenderType == "app" || ev.Sender.SenderType == "bot" {
		return drop("sender_is_bot")
	}
	if ev.Message.ChatType != "group" {
		return drop("chat_not_group")
	}
	projectID, bound := fcfg.projectFor(ev.Message.ChatID)
	if !bound {
		return drop("chat_not_bound")
	}
	if !ev.Message.BotMentioned(fcfg.BotOpenID) {
		return drop("bot_not_mentioned")
	}
	if ev.Message.Type != "text" || strings.TrimSpace(ev.Message.Text) == "" {
		return drop("unsupported_content")
	}
	if ev.Message.ChatID == "" || ev.Message.MessageID == "" {
		return drop("missing_message_ref")
	}
	// 真人建单前提：身份已 bound（machine/未绑定绝不建单）。
	if userID == "" {
		return drop("identity_unbound")
	}

	sub, err := s.memberSubject(ctx, s.q(), wsID, userID)
	if err != nil {
		return "", "dropped", nil // 映射失效（成员被移出）：拒绝建单但事件记账不报错
	}
	// 建单权限按映射用户真实角色判定（与 CreateIssue 同一 Gate 入口）：
	// readonly 成员不得经群消息建单，这里 drop 记脊柱而不是 500。
	if err := s.authorize(ctx, sub, "create", "issue", ""); err != nil {
		return drop("creator_not_allowed")
	}
	in := CreateIssueInput{
		ProjectID:   projectID,
		Title:       imIssueTitle(ev.Message.Text),
		Description: imIssueDescription(ev.Message),
		Source:      "im",
	}
	var issueID, verdict string
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if b, berr := q.GetChannelBindingByMessage(ctx, sqlc.GetChannelBindingByMessageParams{
			WorkspaceID: wsID, Provider: "feishu",
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID),
		}); berr == nil {
			// 同一消息已建过单（不同 event_id 的重推）：幂等返回原单，不再建。
			issueID, verdict = b.IssueID, "duplicate"
			return nil
		} else if !errors.Is(berr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_channel_binding", berr.Error())
		}
		iss, cerr := s.createIssueInTx(ctx, tx, q, wsID, sub, in, "todo", "ci", "im")
		if cerr != nil {
			return cerr
		}
		bind, berr := q.InsertChannelBinding(ctx, sqlc.InsertChannelBindingParams{
			ID: ids.New(), WorkspaceID: wsID, Provider: "feishu", IssueID: iss.ID,
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID), Direction: "in",
		})
		if berr != nil {
			if isUniqueViolation(berr) {
				// 并发双推：让整事务回滚，重放侧看到 duplicate（issue 不重复）。
				verdict = "duplicate"
				return errBindingRace
			}
			return newError(httpStatusInternal, "insert_channel_binding", berr.Error())
		}
		// 同事务留「这条群消息变成了这张单」的脊柱事件（链与业务写原子成立）。
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub,
			"inbound.im_issue", "channel_binding", bind.ID, "", "",
			map[string]any{
				"event_id": feishuDedupKey(ev), "chat_id": ev.Message.ChatID,
				"message_id": ev.Message.MessageID, "issue_id": iss.ID,
			}); aerr != nil {
			return aerr
		}
		issueID, verdict = iss.ID, "accept"
		return nil
	})
	if errors.Is(err, errBindingRace) {
		if b, berr := s.q().GetChannelBindingByMessage(ctx, sqlc.GetChannelBindingByMessageParams{
			WorkspaceID: wsID, Provider: "feishu",
			ChatID: ev.Message.ChatID, ThreadID: optStr(ev.Message.MessageID),
		}); berr == nil {
			issueID = b.IssueID
		}
		return issueID, "duplicate", nil
	}
	if err != nil {
		return "", "error", err
	}
	return issueID, verdict, nil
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

// imIssueDescription 保留消息全文并附来源脚注（人可从单回溯到群消息）。
func imIssueDescription(m feishu.Message) string {
	return strings.TrimSpace(m.Text) +
		"\n\n—— 来自飞书群聊 " + m.ChatID + "（消息 " + m.MessageID + "）"
}

// errBindingRace 是内部哨兵：绑定唯一键竞争（并发双推），事务级回滚信号。
var errBindingRace = errors.New("service: channel binding race")
