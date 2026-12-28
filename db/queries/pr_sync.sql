-- MISON-43：PR 状态回流的读回任务队列（webhook 事件 → VCS 读回）。
-- 队列语义复制 gate_pr_delivery 口径：事务内入队、循环认领、退避重试、触顶 failed 留痕。

-- name: EnqueuePRSyncJob :exec
-- 入站 merge_request/pipeline 事件驱动的读回提示：同仓短时间多条事件合并成一条
-- 待执行任务（repo 维度部分唯一索引）；已 done/failed 的历史行不阻塞再次入队。
INSERT INTO pr_sync_job (id, workspace_id, repo_id)
VALUES ($1, $2, $3)
ON CONFLICT (repo_id) WHERE state = 'pending' DO NOTHING;

-- name: ListDuePRSyncWorkspaces :many
-- 读回循环先取"有到点任务"的空间集，再按空间认领（同 gate 投递）。
SELECT DISTINCT workspace_id FROM pr_sync_job
WHERE state = 'pending' AND available_at <= now();

-- name: ClaimPRSyncBatch :many
-- 按空间认领一批到点任务：pending → inflight、attempts+1。
WITH picked AS (
  SELECT id FROM pr_sync_job
  WHERE state = 'pending' AND pr_sync_job.workspace_id = sqlc.arg('workspace_id') AND available_at <= now()
  ORDER BY available_at, id
  LIMIT sqlc.arg('batch_limit')
  FOR UPDATE SKIP LOCKED
)
UPDATE pr_sync_job j
SET state = 'inflight', attempts = j.attempts + 1, updated_at = now()
FROM picked
WHERE j.id = picked.id
RETURNING j.*;

-- name: ReclaimStalePRSyncJobs :execresult
-- 崩溃恢复：inflight 超宽限期重回 pending（attempts 已计数，不突破重试上限）。
UPDATE pr_sync_job
SET state = 'pending', updated_at = now(),
    last_error = COALESCE(last_error, 'claim_timeout')
WHERE state = 'inflight' AND updated_at < now() - make_interval(secs => sqlc.arg('stale_secs')::int);

-- name: MarkPRSyncJobDone :execresult
UPDATE pr_sync_job
SET state = 'done', done_at = now(), last_error = NULL, updated_at = now()
WHERE state = 'inflight' AND pr_sync_job.id = sqlc.arg('id');

-- name: DeferPRSyncJob :execresult
-- 读回失败：退避重试；attempts 达上限落 failed 终态留 last_error（可观测，不静默）。
UPDATE pr_sync_job
SET state = CASE WHEN attempts >= sqlc.arg('max_attempts')::int THEN 'failed' ELSE 'pending' END,
    available_at = now() + make_interval(secs => sqlc.arg('backoff_secs')::int),
    last_error = sqlc.arg('last_error'),
    updated_at = now()
WHERE state = 'inflight' AND pr_sync_job.id = sqlc.arg('id');

-- name: GetPRSyncJobByRepo :many
-- 测试与排障：按仓库读任务台账（新在前）。
SELECT * FROM pr_sync_job
WHERE workspace_id = $1 AND repo_id = $2
ORDER BY created_at DESC, id;
