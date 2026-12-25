package service

// MISON-17（M5-B）：事件驱动站内通知 + 收件箱（SPEC-P1-01 §4-11 Should、SPEC-P1-02 §11）。
//
// 写侧：notifyRunTx 由 run.go / markBlocked / ReviewRun 在事务内挂钩调用，与业务写、审计
// 同事务提交——与事件脊柱同一条规矩，不存在"状态变了却没人被通知"的静默中间态；通知写
// 失败即整体回滚，错误照旧上浮（可在日志看见）。
//
// 受众（ADR-014"可见≠可调用"在通知方向的对应面：只发给有权限看到该 issue 的人）：
// issue 发起人 + 项目成员（仅 member_type='user'，agent 不是站内收件人）；真人 actor
// 自己触发的动作不再给自己发通知（打回/合并的人不需要被提醒）。
// user_notify_pref（channel×kind 粒度）在投递时判定，'*' 通配整渠道静音：
// channel=inapp 是"默认开、列静音"；channel=feishu（MISON-36 启用）是"默认关、
// 显式 opt-in"，且投递只到 external_identity 已映射的人（无映射静默回落站内）。
//
// 读侧：收件箱是个人视图，服务方法强制 actor_type=user + workspace 作用域，行查询一律
// (workspace_id, user_id) 双限定——跨人/跨空间按不存在处理，不泄露他人是否收到过。

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// notifyRefReasonMaxRunes 是 ref 快照里 reason 的截断长度：打回原因进收件箱直读，
// 但不把整段 markdown 塞进每行通知（收件箱列表要能一眼扫完）。
const notifyRefReasonMaxRunes = 200

// notifyRunTx 为一次 run 事件生成站内通知。kind ∈ domain.Notify*；run 取事件的
// IssueID/ID；reason 是迁移原因/打回理由（可空，进 ref 快照）。
func (s *Service) notifyRunTx(ctx context.Context, q *sqlc.Queries, wsID string,
	sub authz.Subject, run sqlc.Run, kind, reason string,
) error {
	iss, err := q.GetIssueNotifySource(ctx, sqlc.GetIssueNotifySourceParams{
		WorkspaceID: wsID, ID: run.IssueID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// issue 已软删：没人需要被通知。这是合法的并发收尾，不是错误。
		return nil
	}
	if err != nil {
		return newError(httpStatusInternal, "notify_issue_lookup", err.Error())
	}
	recipients, err := notifyRecipients(ctx, q, wsID, iss, sub)
	if err != nil {
		return err
	}
	// MISON-36：群回推是 issue 属性（有入站绑定才投），与受众集合无关——
	// 评审人自己批准时 recipients 可能为空，但群里必须看得到"已合入"。
	if err := s.enqueueFeishuChatTx(ctx, q, wsID, iss.ID, iss.Number, iss.Title,
		run.ID, kind, reason); err != nil {
		return err
	}
	if len(recipients) == 0 {
		return nil
	}
	ref, err := marshalJSON(map[string]any{
		"issue_id":     iss.ID,
		"issue_number": iss.Number,
		"issue_title":  iss.Title,
		"run_id":       run.ID,
		"reason":       clipRunes(reason, notifyRefReasonMaxRunes),
	})
	if err != nil {
		return newError(httpStatusInternal, "encode_notify_ref", err.Error())
	}
	for _, uid := range recipients {
		muted, err := inboxKindMuted(ctx, q, wsID, uid, kind)
		if err != nil {
			return err
		}
		if muted {
			continue
		}
		if _, err := q.CreateNotification(ctx, sqlc.CreateNotificationParams{
			ID: ids.New(), WorkspaceID: wsID, UserID: uid, Kind: kind, Ref: ref,
		}); err != nil {
			return newError(httpStatusInternal, "create_notification", err.Error())
		}
	}
	// MISON-36：飞书私聊提醒与站内静音互不牵连（渠道判定独立），入队同事务；
	// 未开启或无身份映射的收件人在 helper 内静默跳过（回落站内）。
	return s.enqueueFeishuDMsTx(ctx, q, wsID, recipients, iss.ID, iss.Number, iss.Title,
		run.ID, kind, reason)
}

// notifyRecipients 解析受众并去重：发起人优先，其后项目人成员；剔除真人 actor 自己。
func notifyRecipients(ctx context.Context, q *sqlc.Queries, wsID string,
	iss sqlc.GetIssueNotifySourceRow, sub authz.Subject,
) ([]string, error) {
	seen := make(map[string]bool, 4)
	out := make([]string, 0, 4)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		if sub.ActorType == string(domain.ActorUser) && id == sub.ActorID {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	add(iss.OriginatorUserID)
	if iss.ProjectID != "" {
		members, err := q.ListProjectUserMemberIDs(ctx, sqlc.ListProjectUserMemberIDsParams{
			WorkspaceID: wsID, ProjectID: iss.ProjectID,
		})
		if err != nil {
			return nil, newError(httpStatusInternal, "notify_project_members", err.Error())
		}
		for _, id := range members {
			add(id)
		}
	}
	return out, nil
}

// inboxKindMuted 判定该收件人是否把这一 kind 的站内通知静音。
func inboxKindMuted(ctx context.Context, q *sqlc.Queries, wsID, userID, kind string) (bool, error) {
	kinds, err := q.ListMutedInboxKinds(ctx, sqlc.ListMutedInboxKindsParams{
		WorkspaceID: wsID, UserID: userID,
	})
	if err != nil {
		return false, newError(httpStatusInternal, "notify_pref_lookup", err.Error())
	}
	for _, k := range kinds {
		if k == kind || k == domain.NotifyKindAll {
			return true, nil
		}
	}
	return false, nil
}

// requireInboxScope 收件箱读写的作用域：人本人 + workspace。agent token 显式拒绝——
// 站内通知的人类收件箱不是 agent 的可见面（"简报透明化"走 /agents/{id}/brief，不是这里）。
func (s *Service) requireInboxScope(sub authz.Subject) (string, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return "", err
	}
	if sub.ActorType != string(domain.ActorUser) {
		return "", errForbidden("actor_not_allowed", "站内收件箱只对人类收件人开放")
	}
	return wsID, nil
}

// ListInbox 个人收件箱：onlyUnread=true 只看未读，nil/false 列全部；同时返回全量
// 未读数（角标复用同一次查询的 count，不额外翻页）。
func (s *Service) ListInbox(ctx context.Context, sub authz.Subject, onlyUnread *bool,
	limit, offset int32,
) ([]sqlc.Notification, int64, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q().ListNotifications(ctx, sqlc.ListNotificationsParams{
		WorkspaceID: wsID, UserID: sub.ActorID, OnlyUnread: onlyUnread,
		Limit: clampLimit(limit), Offset: maxInt32(offset, 0),
	})
	if err != nil {
		return nil, 0, newError(httpStatusInternal, "list_notifications", err.Error())
	}
	unread, err := s.q().CountUnreadNotifications(ctx, sqlc.CountUnreadNotificationsParams{
		WorkspaceID: wsID, UserID: sub.ActorID,
	})
	if err != nil {
		return nil, 0, newError(httpStatusInternal, "count_unread", err.Error())
	}
	return rows, unread, nil
}

// UnreadInboxCount 是顶栏角标的轻量查询。
func (s *Service) UnreadInboxCount(ctx context.Context, sub authz.Subject) (int64, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return 0, err
	}
	n, err := s.q().CountUnreadNotifications(ctx, sqlc.CountUnreadNotificationsParams{
		WorkspaceID: wsID, UserID: sub.ActorID,
	})
	if err != nil {
		return 0, newError(httpStatusInternal, "count_unread", err.Error())
	}
	return n, nil
}

// MarkInboxRead 标记单条已读。不存在/不归属本人都按 404（不区分"别人的"与"没有的"）；
// 已读的行重复调用命中 0 行更新，幂等成功。
func (s *Service) MarkInboxRead(ctx context.Context, sub authz.Subject, id string) error {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return err
	}
	if strings.TrimSpace(id) == "" {
		return errInvalid("notification_id_required", "缺少通知 id")
	}
	return s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := q.GetNotification(ctx, sqlc.GetNotificationParams{
			WorkspaceID: wsID, UserID: sub.ActorID, ID: id,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("notification", id)
			}
			return newError(httpStatusInternal, "get_notification", err.Error())
		}
		if err := q.MarkNotificationRead(ctx, sqlc.MarkNotificationReadParams{
			WorkspaceID: wsID, UserID: sub.ActorID, ID: id,
		}); err != nil {
			return newError(httpStatusInternal, "mark_notification_read", err.Error())
		}
		return nil
	})
}

// MarkAllInboxRead 全部置已读（read-all）。幂等：第二次调用没有未读行可动，
// updated=0 仍是成功。
func (s *Service) MarkAllInboxRead(ctx context.Context, sub authz.Subject) (int64, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return 0, err
	}
	var affected int64
	err = s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		res, err := q.MarkAllNotificationsRead(ctx, sqlc.MarkAllNotificationsReadParams{
			WorkspaceID: wsID, UserID: sub.ActorID,
		})
		if err != nil {
			return newError(httpStatusInternal, "mark_all_read", err.Error())
		}
		affected = res.RowsAffected()
		return nil
	})
	return affected, err
}

// ListNotifyPrefs 读本人通知偏好（含通配行）。
func (s *Service) ListNotifyPrefs(ctx context.Context, sub authz.Subject) ([]sqlc.UserNotifyPref, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return nil, err
	}
	rows, err := s.q().ListUserNotifyPrefs(ctx, sqlc.ListUserNotifyPrefsParams{
		WorkspaceID: wsID, UserID: sub.ActorID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_notify_prefs", err.Error())
	}
	return rows, nil
}

// NotifyPrefInput 是一条 (channel, kind) 粒度的开关。kind 允许 '*'（整渠道静音）。
type NotifyPrefInput struct {
	Channel string
	Kind    string
	Enabled bool
}

// SetNotifyPref 写一条偏好。渠道判定按接通状态如实来（MISON-36）：
// inapp/feishu 已接通可开关；email 本期未接通——开关写了也不生效，
// 显式拒绝不装样子（后补计划见 CHANGELOG）。feishu 的"可用性"还有个人维度
// （external_identity 映射），那是投递侧静默回落的事，不拦配置。
func (s *Service) SetNotifyPref(ctx context.Context, sub authz.Subject, in NotifyPrefInput) (sqlc.UserNotifyPref, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return sqlc.UserNotifyPref{}, err
	}
	channel := strings.TrimSpace(in.Channel)
	if channel == "" {
		channel = "inapp"
	}
	switch channel {
	case "inapp", "feishu":
	case "email":
		return sqlc.UserNotifyPref{}, errInvalid("channel_not_available",
			"email 渠道本期未接通（P1b 只接通 inapp/feishu），开关暂不开放")
	default:
		return sqlc.UserNotifyPref{}, errInvalid("unknown_channel",
			"渠道只能是 inapp|feishu（email 未接通）")
	}
	kind := strings.TrimSpace(in.Kind)
	if !validNotifyKind(kind) {
		return sqlc.UserNotifyPref{}, errInvalid("invalid_notify_kind",
			"kind 只能是 "+strings.Join(domain.NotifyKinds, "|")+" 或 "+domain.NotifyKindAll)
	}
	var out sqlc.UserNotifyPref
	err = s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var perr error
		out, perr = q.UpsertUserNotifyPref(ctx, sqlc.UpsertUserNotifyPrefParams{
			WorkspaceID: wsID, UserID: sub.ActorID, Channel: channel, Kind: kind, Enabled: in.Enabled,
		})
		if perr != nil {
			return newError(httpStatusInternal, "upsert_notify_pref", perr.Error())
		}
		return nil
	})
	return out, err
}

func validNotifyKind(k string) bool {
	if k == domain.NotifyKindAll {
		return true
	}
	for _, v := range domain.NotifyKinds {
		if v == k {
			return true
		}
	}
	return false
}

// clipRunes 按 rune 截断（中文 reason 不能按字节砍出半个字）。
func clipRunes(v string, max int) string {
	r := []rune(v)
	if len(r) <= max {
		return v
	}
	return string(r[:max])
}

func maxInt32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}
