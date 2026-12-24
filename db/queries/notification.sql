-- MISON-17（M5-B）：事件驱动站内通知 + 收件箱（SPEC-P1-02 §11）。
-- 约定：
--   - 写侧与业务写同事务（service/notification.go 的 notifyRunTx），通知失败即整体回滚，
--     不存在"状态变了但没人被通知"的静默中间态；
--   - 读侧一律 (workspace_id, user_id) 双限定（ADR-014）：收件箱是个人视图，
--     跨人/跨空间按不存在处理，不泄露他人是否收到过。
--   - 受众（事件时快照）：issue 发起人 + 项目成员（仅 member_type='user'）；
--     agent 成员不收站内通知；触发动作的人自己不给自己发。

-- name: GetIssueNotifySource :one
-- 通知受众解析用的最小投影：软删的 issue 不再投递（收件箱里历史行仍可见，ref 已带快照）。
SELECT id, number, title,
       COALESCE(originator_user_id, '')::text AS originator_user_id,
       COALESCE(project_id, '')::text AS project_id
FROM issue
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: ListProjectUserMemberIDs :many
SELECT member_id FROM project_member
WHERE workspace_id = $1 AND project_id = $2 AND member_type = 'user'
ORDER BY member_id;

-- name: ListMutedInboxKinds :many
-- 静音判定（channel=inapp）：返回 enabled=false 的 kind 集合，'*' 通配全部。
SELECT kind FROM user_notify_pref
WHERE workspace_id = $1 AND user_id = $2 AND channel = 'inapp' AND enabled = false;

-- name: CreateNotification :one
INSERT INTO notification (id, workspace_id, user_id, kind, channel, ref)
VALUES ($1, $2, $3, $4, 'inapp', $5)
RETURNING *;

-- name: ListNotifications :many
-- only_unread=true 只看未读；NULL/false 一律列全部（收件箱没有"只看已读"的用法，
-- 把 false 解释成已读过滤只会得到让人困惑的空列表）。
SELECT * FROM notification
WHERE workspace_id = $1 AND user_id = $2
  AND (sqlc.narg('only_unread')::bool IS DISTINCT FROM true OR read = false)
ORDER BY created_at DESC, id DESC
LIMIT $3 OFFSET $4;

-- name: CountUnreadNotifications :one
SELECT count(*)::bigint AS unread FROM notification
WHERE workspace_id = $1 AND user_id = $2 AND read = false;

-- name: GetNotification :one
SELECT * FROM notification
WHERE workspace_id = $1 AND user_id = $2 AND id = $3;

-- name: MarkNotificationRead :exec
-- 只动自己的未读行；已读重复调用 0 行受影响，天然幂等。
UPDATE notification SET read = true
WHERE workspace_id = $1 AND user_id = $2 AND id = $3 AND read = false;

-- name: MarkAllNotificationsRead :execresult
UPDATE notification SET read = true
WHERE workspace_id = $1 AND user_id = $2 AND read = false;

-- name: ListUserNotifyPrefs :many
SELECT * FROM user_notify_pref
WHERE workspace_id = $1 AND user_id = $2
ORDER BY channel, kind;

-- name: UpsertUserNotifyPref :one
INSERT INTO user_notify_pref (workspace_id, user_id, channel, kind, enabled)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, user_id, channel, kind)
DO UPDATE SET enabled = EXCLUDED.enabled
RETURNING *;
