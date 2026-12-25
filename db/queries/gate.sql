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

-- MISON-39 返修：head 推进作废 pending + 降级 PR 留痕的持久投递（outbox）。

-- name: StalePendingGateRequestsByPR :many
-- PR 登记发现 head 已推进：该 PR 全部旧 pending 同事务置 stale。
-- 评审窗口只属于登记时的 head——新 head 必须重开请求、重新计时。
UPDATE gate_review_request
SET state = 'stale'
WHERE workspace_id = $1 AND pr_id = $2 AND state = 'pending'
RETURNING *;

-- name: InsertGateDelivery :exec
-- 降级 PR 留痕与降级状态同事务入队；唯一索引保证一个请求至多一条（幂等重放）。
INSERT INTO gate_pr_delivery (id, workspace_id, gate_request_id, pr_id, body)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (gate_request_id) DO NOTHING;

-- name: GetGateDeliveryByRequest :one
SELECT * FROM gate_pr_delivery WHERE workspace_id = $1 AND gate_request_id = $2;

-- name: ClaimGateDeliveryBatch :many
-- 投递循环认领：到点 pending 整批置 inflight、attempts+1（复制 feishu_outbound 口径）。
WITH picked AS (
  SELECT id FROM gate_pr_delivery
  WHERE state = 'pending' AND gate_pr_delivery.workspace_id = sqlc.arg('workspace_id') AND available_at <= now()
  ORDER BY available_at, id
  LIMIT sqlc.arg('batch_limit')
  FOR UPDATE SKIP LOCKED
)
UPDATE gate_pr_delivery d
SET state = 'inflight', attempts = d.attempts + 1, updated_at = now()
FROM picked
WHERE d.id = picked.id
RETURNING d.*;

-- name: ReclaimStaleGateDelivery :execresult
-- 崩溃恢复：inflight 超宽限期重回 pending（attempts 已计数，不突破重试上限）。
UPDATE gate_pr_delivery
SET state = 'pending', updated_at = now(),
    last_error = COALESCE(last_error, 'claim_timeout')
WHERE state = 'inflight' AND updated_at < now() - make_interval(secs => sqlc.arg('stale_secs')::int);

-- name: MarkGateDeliverySent :execresult
UPDATE gate_pr_delivery
SET state = 'sent', sent_at = now(), last_error = NULL, updated_at = now()
WHERE state = 'inflight' AND gate_pr_delivery.id = sqlc.arg('id');

-- name: DeferGateDelivery :execresult
-- 发送失败：退避重试；attempts 达上限落 failed 终态留 last_error（可观测，不静默）。
UPDATE gate_pr_delivery
SET state = CASE WHEN attempts >= sqlc.arg('max_attempts')::int THEN 'failed' ELSE 'pending' END,
    available_at = now() + make_interval(secs => sqlc.arg('backoff_secs')::int),
    last_error = sqlc.arg('last_error'),
    updated_at = now()
WHERE state = 'inflight' AND gate_pr_delivery.id = sqlc.arg('id');

-- name: ListDueGateDeliveryWorkspaces :many
-- 投递循环先取"有到点行"的空间集，再按空间认领（复制 feishu 循环的空间维度）。
SELECT DISTINCT workspace_id FROM gate_pr_delivery
WHERE state = 'pending' AND available_at <= now();
