-- 入站回调三要件（MISON-12 / SPEC-P1-03 §0）：去重、外部身份映射、未绑定认领、webhook 配置。

-- name: InsertEventDedup :one
INSERT INTO external_event_dedup (id, workspace_id, provider, external_event_id)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetExternalIdentity :one
SELECT * FROM external_identity
WHERE workspace_id = $1 AND provider = $2 AND external_user_id = $3;

-- name: GetPendingClaim :one
SELECT * FROM pending_claim
WHERE workspace_id = $1 AND provider = $2 AND external_user_id = $3 AND status = 'pending';

-- name: InsertPendingClaim :one
INSERT INTO pending_claim (id, workspace_id, provider, external_user_id, payload)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetRepoWebhookByRepo :one
SELECT * FROM repo_webhook WHERE repo_id = $1 ORDER BY id LIMIT 1;

-- name: ListIntegrationsByProvider :many
SELECT * FROM integration WHERE provider = $1;

-- name: UpsertRepoWebhook :one
INSERT INTO repo_webhook (id, repo_id, event_kinds, secret_ref, sign_algo, header_name, delivery_state, last_verified_at)
VALUES ($1, $2, $3, sqlc.narg('secret_ref'), $4, $5, 'active', now())
ON CONFLICT (repo_id) DO UPDATE SET
  event_kinds = EXCLUDED.event_kinds,
  secret_ref = COALESCE(EXCLUDED.secret_ref, repo_webhook.secret_ref),
  sign_algo = EXCLUDED.sign_algo,
  header_name = EXCLUDED.header_name,
  delivery_state = 'active',
  last_verified_at = now()
RETURNING *;

-- name: MarkIntegrationVerified :one
UPDATE integration SET status = 'active', verified_at = now()
WHERE workspace_id = $1 AND provider = $2
RETURNING *;

-- name: GetRepoByID :one
-- 入站回调只有 repo id，先按 id 归属 workspace（租户过滤在归属后进行）。
SELECT * FROM repo WHERE id = $1;

-- MISON-35（M3-E）飞书入站：integration 配置面与入站通道绑定。

-- name: GetIntegrationByID :one
-- WS 侧按连接归属的 integration id 复核（行可能在运行期被删/改）。
SELECT * FROM integration WHERE id = $1;

-- name: GetIntegrationByWorkspace :one
SELECT * FROM integration WHERE workspace_id = $1 AND provider = $2;

-- name: UpsertIntegrationConfig :one
-- 首建或密钥轮换：整行按新值落，status 由调用方给（轮换后必须重新 verify），
-- verified_at 清零——凭据变了，旧的连通性结论不再成立。
-- 仅改 config 的更新走 UpdateIntegrationConfigOnly，不清验证态。
INSERT INTO integration (id, workspace_id, provider, config, secret_ref, sign_algo, header_name, status)
VALUES ($1, $2, $3, $4, sqlc.narg('secret_ref'), $5, $6, $7)
ON CONFLICT (workspace_id, provider) DO UPDATE SET
  config = EXCLUDED.config,
  secret_ref = COALESCE(EXCLUDED.secret_ref, integration.secret_ref),
  sign_algo = EXCLUDED.sign_algo,
  header_name = EXCLUDED.header_name,
  status = EXCLUDED.status,
  verified_at = NULL
RETURNING *;

-- name: UpdateIntegrationConfigOnly :one
UPDATE integration SET config = $3
WHERE workspace_id = $1 AND provider = $2
RETURNING *;

-- name: ListActiveIntegrationsByProvider :many
-- 出站长连接监督器轮询用：只取已验证（active）的配置行。
SELECT * FROM integration WHERE provider = $1 AND status = 'active'
ORDER BY workspace_id;

-- name: InsertChannelBinding :one
INSERT INTO channel_binding (id, workspace_id, provider, issue_id, chat_id, thread_id, direction)
VALUES ($1, $2, $3, $4, $5, sqlc.narg('thread_id'), $6)
RETURNING *;

-- name: GetChannelBindingByMessage :one
-- 入站幂等终防线：thread_id 存飞书 message_id（0015 部分唯一索引同口径）。
SELECT * FROM channel_binding
WHERE workspace_id = $1 AND provider = $2 AND chat_id = $3 AND thread_id = $4 AND direction = 'in';

-- name: EventDedupExists :one
-- 长连接 IM 路径先查后写：去重行的落库与建单事务原子（见 service/feishu_inbound.go
-- MISON-35 P0 修复），这里只做「是否已消费过」的前置判定。
SELECT 1 AS found FROM external_event_dedup
WHERE workspace_id = $1 AND provider = $2 AND external_event_id = $3;
