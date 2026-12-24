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
