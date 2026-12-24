-- MISON-32（M3-C）：外部身份待认领队列的读写口。
-- 列表只选队列需要的列（payload 原文一律不选：来件事件体属外部不可信内容，
-- 队列语义只需要身份键与时间），聚合子查询给出同一外部身份的来件摘要。

-- name: ListPendingClaims :many
SELECT pc.id, pc.workspace_id, pc.provider, pc.external_user_id, pc.status,
       pc.claimed_by, pc.claimed_at, pc.created_at,
       agg.inbound_count, agg.first_seen, agg.last_seen
FROM pending_claim pc
JOIN LATERAL (
  SELECT count(*) AS inbound_count,
         min(p2.created_at)::timestamptz AS first_seen,
         max(p2.created_at)::timestamptz AS last_seen
  FROM pending_claim p2
  WHERE p2.workspace_id = pc.workspace_id
    AND p2.provider = pc.provider
    AND p2.external_user_id = pc.external_user_id
) agg ON TRUE
WHERE pc.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('provider')::text IS NULL OR pc.provider = sqlc.narg('provider')::text)
  AND (sqlc.narg('status')::text IS NULL OR pc.status = sqlc.narg('status')::text)
  AND (
    -- viewer_user_id 为空 = 管理员视角（全量）；非空只留与自己相关的：
    -- 未认领件（任何成员都可自认领）、自己绑定的、或外部身份已挂到自己名下的。
    sqlc.narg('viewer_user_id')::text IS NULL
    OR pc.status = 'pending'
    OR pc.claimed_by = sqlc.narg('viewer_user_id')::text
    OR EXISTS (
      SELECT 1 FROM external_identity ei
      WHERE ei.workspace_id = pc.workspace_id
        AND ei.provider = pc.provider
        AND ei.external_user_id = pc.external_user_id
        AND ei.user_id = sqlc.narg('viewer_user_id')::text
    )
  )
ORDER BY agg.last_seen DESC, pc.created_at DESC
LIMIT sqlc.arg('limit_val') OFFSET sqlc.arg('offset_val');

-- name: GetPendingClaimByID :one
SELECT * FROM pending_claim WHERE workspace_id = $1 AND id = $2;

-- name: BindPendingClaim :one
UPDATE pending_claim
SET status = 'bound', claimed_by = $3, claimed_at = $4
WHERE workspace_id = $1 AND id = $2 AND status = 'pending'
RETURNING *;

-- name: DismissPendingClaim :one
UPDATE pending_claim
SET status = 'dropped'
WHERE workspace_id = $1 AND id = $2 AND status = 'pending'
RETURNING *;

-- name: UpsertExternalIdentity :one
-- 同键幂等 upsert：不重复行；DO UPDATE 的 WHERE 保证"已绑定他人"时不改写
-- （零行返回，服务层回读区分冲突），解绑/换绑不在本期范围。
INSERT INTO external_identity (id, workspace_id, provider, external_user_id, user_id, verified_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (workspace_id, provider, external_user_id) DO UPDATE
SET user_id = EXCLUDED.user_id, verified_at = now()
WHERE external_identity.user_id IS NULL
   OR external_identity.user_id = ''
   OR external_identity.user_id = EXCLUDED.user_id
RETURNING *;
