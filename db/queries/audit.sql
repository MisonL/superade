-- 事件脊柱（SPEC-P1-02 §8 / SPEC-P1-03 §6）：链头串行 + append-only 事件。

-- name: EnsureChainHead :one
-- 创世：无链头时建 last_seq=0 / last_hash=32 字节全零；已有链头不覆盖（0 行返回）。
INSERT INTO chain_head (workspace_id, last_seq, last_hash)
VALUES ($1, 0, $2)
ON CONFLICT (workspace_id) DO NOTHING
RETURNING *;

-- name: LockChainHead :one
SELECT * FROM chain_head
WHERE workspace_id = $1
FOR UPDATE;

-- name: UpsertChainHead :one
INSERT INTO chain_head (workspace_id, last_seq, last_hash)
VALUES ($1, $2, $3)
ON CONFLICT (workspace_id) DO UPDATE
SET last_seq = EXCLUDED.last_seq, last_hash = EXCLUDED.last_hash
RETURNING *;

-- name: AppendAuditEvent :one
INSERT INTO event (workspace_id, seq, ts, actor_type, actor_id, verb, object_type, object_id, run_id, reason, payload, prev_hash, hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: ListAuditEvents :many
SELECT * FROM event
WHERE workspace_id = $1 AND seq > $2
ORDER BY seq
LIMIT $3;

-- name: GetChainHead :one
SELECT * FROM chain_head WHERE workspace_id = $1;

-- name: CanonicalJSON :one
SELECT ($1::jsonb)::text AS canonical;
