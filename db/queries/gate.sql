-- MISON-39（ADR-019）：验收门分级的查询集。
-- 命名沿用 pr_unit.sql 风格（ws 维度过滤 + FOR UPDATE 供事务内判定）。

-- name: CreateGateRequest :one
INSERT INTO gate_review_request (
  id, workspace_id, pr_id, run_id, issue_id,
  requester_type, requester_id, verifier_agent_id, head_sha, categories,
  state, reason, requested_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending', $11, $12)
RETURNING *;

-- name: GetGateRequest :one
SELECT * FROM gate_review_request WHERE workspace_id = $1 AND id = $2;

-- name: GetGateRequestForUpdate :one
SELECT * FROM gate_review_request WHERE workspace_id = $1 AND id = $2 FOR UPDATE;

-- name: GetPendingGateRequest :one
-- 同一 PR 至多一条 pending（部分唯一索引 gate_request_pending_once 兜底）。
SELECT * FROM gate_review_request
WHERE workspace_id = $1 AND pr_id = $2 AND state = 'pending'
LIMIT 1;

-- name: ListGateRequestsByPR :many
SELECT * FROM gate_review_request
WHERE workspace_id = $1 AND pr_id = $2
ORDER BY requested_at DESC, id;

-- name: MarkGateRequestStale :exec
-- 重开评审（修复后推了新 head）时旧 pending 同事务置 stale，不静默丢结论请求。
UPDATE gate_review_request
SET state = 'stale'
WHERE workspace_id = $1 AND id = $2 AND state = 'pending';

-- name: SetGateRequestVerdict :one
UPDATE gate_review_request
SET state = $3,
    finding = sqlc.narg('finding'),
    reason = $4,
    decided_at = $5
WHERE workspace_id = $1 AND id = $2 AND state = 'pending'
RETURNING *;

-- name: SetGateRequestDowngraded :one
UPDATE gate_review_request
SET state = 'downgraded',
    downgraded_at = $3,
    rework_issue_id = sqlc.narg('rework_issue_id'),
    reason = $4
WHERE workspace_id = $1 AND id = $2 AND state = 'pending'
RETURNING *;

-- name: SetPRGateClass :exec
-- 登记/更新 PR 时重写判定快照（head 变了类别可能变）。
UPDATE pr_ref
SET gate_class = $3,
    gate_categories = $4,
    gate_classified_at = $5
WHERE workspace_id = $1 AND id = $2;
