-- agent / runtime 注册表的最小读与建（MISON-8 只需要：入队前校验 agent 存在、
-- 认领时校验 runtime 存在；完整配置 CRUD 属后续 issue）。

-- name: GetAgent :one
SELECT * FROM agent
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: CreateAgent :one
INSERT INTO agent (id, workspace_id, name, runtime_id, model, instructions, visibility)
VALUES ($1, $2, $3, sqlc.narg('runtime_id'), sqlc.narg('model'), $4, $5)
RETURNING *;

-- name: GetRuntime :one
SELECT * FROM runtime
WHERE workspace_id = $1 AND id = $2;

-- name: CreateRuntime :one
INSERT INTO runtime (id, workspace_id, name, os, arch, status)
VALUES ($1, $2, $3, sqlc.narg('os'), sqlc.narg('arch'), $4)
RETURNING *;

-- name: SetRuntimeStatus :one
UPDATE runtime SET status = $3, last_heartbeat = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;
