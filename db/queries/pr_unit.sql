-- MISON-11（M4-E）：workspace_unit / pr_ref / repo 的领域查询（均带 workspace_id）。

-- ---------------------------------------------------------------- workspace_unit

-- name: CreateWorkspaceUnit :one
INSERT INTO workspace_unit (
  id, workspace_id, kind, branch, path, parent_unit_id, run_id, repo_id, status, last_active_at
)
VALUES (
  $1, $2, $3, sqlc.narg('branch'), sqlc.narg('path'), sqlc.narg('parent_unit_id'),
  sqlc.narg('run_id'), sqlc.narg('repo_id'), $4, sqlc.narg('last_active_at')
)
RETURNING *;

-- name: GetWorkspaceUnit :one
SELECT * FROM workspace_unit
WHERE workspace_id = $1 AND id = $2;

-- name: GetActiveUnitByRun :one
-- 认领时复用：blocked/中断恢复不算新 attempt，沿用仍 active 的工作副本；
-- 打回(abandoned)/orphaned(dirty) 已回收的不会命中，于是下次认领新建一份。
SELECT * FROM workspace_unit
WHERE workspace_id = $1 AND run_id = $2 AND status = 'active'
ORDER BY created_at DESC
LIMIT 1;

-- name: ListWorkspaceUnits :many
SELECT * FROM workspace_unit
WHERE workspace_id = $1
  AND (sqlc.narg('run_id')::text IS NULL OR run_id = sqlc.narg('run_id'))
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: SetWorkspaceUnitStatus :one
-- 回收/终态：进入 merged/abandoned/dirty 时记 recycled_at（幂等：已有值不覆盖）。
UPDATE workspace_unit
SET status = sqlc.arg('status'),
    recycled_at = CASE
      WHEN sqlc.arg('status') IN ('merged','abandoned','dirty')
        THEN COALESCE(recycled_at, now())
      ELSE recycled_at
    END,
    last_active_at = COALESCE(sqlc.narg('last_active_at'), last_active_at)
WHERE workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id')
RETURNING *;

-- name: SetRunUnitID :one
UPDATE run
SET unit_id = sqlc.narg('unit_id'), updated_at = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: AddUnitReference :exec
INSERT INTO unit_reference (unit_id, external_url, issue_key)
VALUES ($1, $2, $3)
ON CONFLICT (unit_id, external_url) DO NOTHING;

-- ---------------------------------------------------------------- repo / pr_ref

-- name: GetRepo :one
SELECT * FROM repo WHERE workspace_id = $1 AND id = $2;

-- name: CreateRepo :one
-- evidence_trusted（MISON-45）：CI 证据回读与验收门分级的受信标记，**必传**——不走
-- narg 缺省，否则将来任何新调用点漏传就会默认建出一条"走正门"的受信行（评审 P3-4）。
-- 管理员预置/部署侧建库传 true；agent 在 PR 登记时自建的行由服务层显式传 false，
-- 不得作为 verified_by=ci 与 standard 分级的依据。列默认 TRUE 只兜 raw SQL 写入
-- （升级前的既有数据），见 migrations/0019。
INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch, auth_secret_id, evidence_trusted)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg('auth_secret_id'), sqlc.arg('evidence_trusted')::boolean)
RETURNING *;

-- name: SetRepoEvidenceTrusted :one
-- MISON-45：管理员（gate.trust_config 口径）经 POST /repos/{id}/verify、token 校验通过
-- 且该行已绑定托管凭据（auth_secret_id 非空）时，把 repo 转正为受信证据源；
-- 只改这一列，不动其它字段。
UPDATE repo SET evidence_trusted = $3
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: CreatePRRef :one
INSERT INTO pr_ref (id, workspace_id, repo_id, run_id, number, url, head_sha, base_sha, review_state, merged)
VALUES ($1, $2, $3, sqlc.narg('run_id'), $4, $5, $6, sqlc.narg('base_sha'), 'open', false)
RETURNING *;

-- name: GetPRRef :one
SELECT * FROM pr_ref WHERE workspace_id = $1 AND id = $2;

-- name: GetPRRefForUpdate :one
SELECT * FROM pr_ref WHERE workspace_id = $1 AND id = $2 FOR UPDATE;

-- name: GetPRRefByRepoNumber :one
SELECT * FROM pr_ref WHERE workspace_id = $1 AND repo_id = $2 AND number = $3;

-- name: GetLatestOpenPRRefByRun :one
-- 证据核验与合并都看该 run 的开放 PR（最新一条）。
SELECT * FROM pr_ref
WHERE workspace_id = $1 AND run_id = $2 AND merged = false
ORDER BY created_at DESC
LIMIT 1;

-- name: ListPRRefsByRun :many
SELECT * FROM pr_ref WHERE workspace_id = $1 AND run_id = $2 ORDER BY created_at DESC;

-- name: UpdatePRRefHead :one
-- PR 更新推送：head/base/url 变更新，旧的 head_sha_verified 作废。
UPDATE pr_ref
SET url = $3,
    head_sha = $4,
    base_sha = sqlc.narg('base_sha'),
    head_sha_verified = false
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: MarkPRRefHeadVerified :one
UPDATE pr_ref
SET head_sha_verified = true
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: MarkPRRefMerged :one
UPDATE pr_ref
SET merged = true,
    review_state = sqlc.arg('review_state'),
    merged_at = COALESCE(merged_at, now()),
    merged_by = sqlc.narg('merged_by'),
    head_sha_verified = true
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: ListRepos :many
SELECT * FROM repo WHERE workspace_id = $1 ORDER BY created_at LIMIT $2 OFFSET $3;

-- name: CountUnitsByRun :one
SELECT count(*) FROM workspace_unit WHERE workspace_id = $1 AND run_id = $2;

-- name: GetFirstProjectRepo :one
SELECT r.* FROM project_repo pr
JOIN repo r ON r.id = pr.repo_id AND r.workspace_id = pr.workspace_id
WHERE pr.workspace_id = $1 AND pr.project_id = $2
ORDER BY r.created_at
LIMIT 1;

-- name: GetRepoByExternal :one
SELECT * FROM repo WHERE workspace_id = $1 AND host_kind = $2 AND external_id = $3;
