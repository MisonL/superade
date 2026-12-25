-- MISON-36（M3-F）飞书回推：入队侧读判定 + 投递态 outbox 的认领与结算。
-- 规矩与 MISON-17 一致：入队写发生在业务事务内（调用方传 tx 绑定的 Queries），
-- 失败整体回滚；外呼永远在事务外，状态结算只走本文件的有界更新。

-- name: ListInboundChatBindings :many
-- 回推落点：该 issue 的原群绑定（M3-E 入站建单时落的 direction='in' 行）。
-- 同一 issue 理论上可被多个群消息引用（当前入站路径一单一绑定，按时间序防御多行）。
SELECT * FROM channel_binding
WHERE workspace_id = $1 AND provider = 'feishu' AND issue_id = $2 AND direction = 'in'
ORDER BY created_at, id;

-- name: ListEnabledFeishuKinds :many
-- 个人提醒判定（channel=feishu）：只有显式开启的行生效（默认关，未配置=不发）。
-- '*' 通配整渠道。与 inapp 的"默认开、列静音"相反——新渠道必须用户主动 opt-in。
SELECT kind FROM user_notify_pref
WHERE workspace_id = $1 AND user_id = $2 AND channel = 'feishu' AND enabled = true;

-- name: GetFeishuExternalIDByUser :one
-- external_user_id 是入站身份键（union_id 优先、回落 open_id，见 MISON-35 注释），
-- 投递时按前缀判型；verified_at 非空才算已绑定（pending_claim 未认领的行不发）。
SELECT external_user_id FROM external_identity
WHERE workspace_id = $1 AND provider = 'feishu' AND user_id = $2 AND verified_at IS NOT NULL
ORDER BY verified_at DESC
LIMIT 1;

-- name: InsertFeishuOutbound :one
INSERT INTO feishu_outbound (
  id, workspace_id, target_kind, issue_id, issue_number, issue_title,
  run_id, user_id, chat_id, thread_id, kind, snippet, available_at
)
VALUES (sqlc.arg('id'), sqlc.arg('workspace_id'), sqlc.arg('target_kind'), sqlc.arg('issue_id'),
  sqlc.arg('issue_number'), sqlc.arg('issue_title'), sqlc.arg('run_id'), sqlc.arg('user_id'),
  sqlc.arg('chat_id'), sqlc.arg('thread_id'), sqlc.arg('kind'), sqlc.arg('snippet'),
  now() + make_interval(secs => sqlc.arg('available_in_secs')::int))
RETURNING *;

-- name: ClaimFeishuOutboundBatch :many
-- 投递循环认领：到点的 pending 行整批置 inflight、attempts+1。
-- FOR UPDATE SKIP LOCKED 保证多副本各领各的，不重复发送。
-- workspace 过滤在调用侧完成（只为已配置 active 集成的空间认领，未配置的行不占重试预算）。
WITH picked AS (
  SELECT id FROM feishu_outbound
  WHERE state = 'pending' AND feishu_outbound.workspace_id = sqlc.arg('workspace_id') AND available_at <= now()
  ORDER BY available_at, id
  LIMIT sqlc.arg('batch_limit')
  FOR UPDATE SKIP LOCKED
)
UPDATE feishu_outbound o
SET state = 'inflight', attempts = o.attempts + 1, updated_at = now()
FROM picked
WHERE o.id = picked.id
RETURNING o.*;

-- name: ReclaimStaleFeishuOutbound :execresult
-- 崩溃恢复：inflight 停留超过宽限期（进程认领后没结算就死了）重回 pending。
-- attempts 已计数，恢复不会突破重试上限。
UPDATE feishu_outbound
SET state = 'pending', updated_at = now(),
    last_error = COALESCE(last_error, 'claim_timeout')
WHERE state = 'inflight' AND updated_at < now() - make_interval(secs => sqlc.arg('stale_secs')::int);

-- name: MarkFeishuOutboundSent :execresult
-- 整批共享一条已发出的消息：批内全部行置 sent（合并投递的每条事件都已随消息到达）。
UPDATE feishu_outbound
SET state = 'sent', sent_at = now(), last_error = NULL, updated_at = now()
WHERE state = 'inflight' AND feishu_outbound.id = ANY (sqlc.arg('ids')::text[]);

-- name: DeferFeishuOutbound :execresult
-- 发送失败：退避后重试；attempts 已达上限的行落 failed 终态留痕（last_error 保留）。
UPDATE feishu_outbound
SET state = CASE WHEN attempts >= sqlc.arg('max_attempts')::int THEN 'failed' ELSE 'pending' END,
    available_at = now() + make_interval(secs => sqlc.arg('backoff_secs')::int),
    last_error = sqlc.arg('last_error'),
    updated_at = now()
WHERE state = 'inflight' AND feishu_outbound.id = ANY (sqlc.arg('ids')::text[]);

-- name: HoldFeishuOutbound :execresult
-- 集成未激活（禁用/删除中/凭据残缺）：整体后移，不消耗重试预算——
-- 误配窗口过后行自然恢复投递，而不是被烧成 failed。
UPDATE feishu_outbound
SET state = 'pending', available_at = now() + make_interval(secs => sqlc.arg('hold_secs')::int), updated_at = now()
WHERE state = 'inflight' AND feishu_outbound.workspace_id = sqlc.arg('workspace_id');

-- name: SuppressFeishuOutbound :execresult
-- 合法不再投递（issue 已软删、身份已解绑等终局判定）：置 suppressed 留痕。
UPDATE feishu_outbound
SET state = 'suppressed', last_error = sqlc.arg('last_error'), updated_at = now()
WHERE state = 'inflight' AND feishu_outbound.id = ANY (sqlc.arg('ids')::text[]);

-- name: CountFeishuOutboundByState :many
-- 队列水位 gauge 的取数（投递循环每轮附带）。
SELECT state, count(*)::bigint AS n
FROM feishu_outbound
WHERE state IN ('pending','inflight','failed')
GROUP BY state;
