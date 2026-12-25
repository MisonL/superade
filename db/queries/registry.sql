-- agent / runtime 注册表的最小读与建（MISON-8 只需要：入队前校验 agent 存在、
-- 认领时校验 runtime 存在；完整配置 CRUD 属后续 issue）。

-- name: GetAgent :one
SELECT * FROM agent
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: CreateAgent :one
-- MISON-39 返修：harness 是"这个数字员工跑在哪套 agent CLI 上"的配置值
-- （claude-code / codex / qoder-cli …），验收门异构评审判定的依据。
INSERT INTO agent (id, workspace_id, name, runtime_id, model, instructions, visibility, harness)
VALUES ($1, $2, $3, sqlc.narg('runtime_id'), sqlc.narg('model'), $4, $5, sqlc.narg('harness'))
RETURNING *;

-- name: SetAgentHarness :one
-- harness 配置变更（含清除：传 NULL）。空 harness 的 agent 不能担任 Verifier。
UPDATE agent SET harness = sqlc.narg('harness')
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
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

-- name: UpsertRuntime :one
-- daemon 注册（WS hello）：按 (workspace_id, name) 幂等 upsert，capabilities 存自报能力。
-- id 只在首次插入使用，重连换 id 不重建行（租约/runtime_secret 挂在旧 id 上）。
INSERT INTO runtime (id, workspace_id, name, os, arch, capabilities, status, last_heartbeat)
VALUES ($1, $2, $3, sqlc.narg('os'), sqlc.narg('arch'), $4, 'online', now())
ON CONFLICT (workspace_id, name) DO UPDATE SET
  os = EXCLUDED.os,
  arch = EXCLUDED.arch,
  capabilities = EXCLUDED.capabilities,
  status = 'online',
  last_heartbeat = now()
RETURNING *;

-- name: TouchRuntimeHeartbeat :one
UPDATE runtime SET status = 'online', last_heartbeat = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: SetRuntimeOffline :one
-- 断连收尾用：daemon 掉线置 offline，调度不再向它 offer（SPEC-P1-03 §3 deferred 回收的前提）。
UPDATE runtime SET status = 'offline', last_heartbeat = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: BindAgentRuntime :one
-- daemon 注册时把 agent 绑到它所在的 runtime：offer 查询按 agent.runtime_id 派发。
-- runtime_id 传 NULL 表示解绑（daemon 下线或 agent 迁走）。
UPDATE agent SET runtime_id = sqlc.narg('runtime_id')
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: ListAgentCandidates :many
-- mention-candidates（SPEC-P1-03 §5）：当前空间可见 agent 的候选集，模糊过滤在 service 层做。
SELECT id, name, runtime_id, harness FROM agent
WHERE workspace_id = $1 AND deleted_at IS NULL
ORDER BY name
LIMIT 50;

-- name: ListUserCandidates :many
SELECT u.id, u.name, u.email, m.role FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.workspace_id = $1
ORDER BY u.name
LIMIT 50;

-- name: ListRuntimes :many
SELECT id, name, os, arch, status, last_heartbeat FROM runtime
WHERE workspace_id = $1
ORDER BY name;
