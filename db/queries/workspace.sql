-- workspace / project 的领域查询（均带 workspace_id，MISON-8）。

-- name: CreateWorkspace :one
-- settings 走 narg + COALESCE：调用方不传（身份侧建空间就是这么调的）时落库取默认 {}，
-- 而不是把 Go 的 nil 当 JSON null 写进去撞 NOT NULL。
INSERT INTO workspace (id, slug, display_name, settings)
VALUES ($1, $2, $3, COALESCE(sqlc.narg('settings')::jsonb, '{}'::jsonb))
RETURNING *;

-- name: GetWorkspace :one
SELECT * FROM workspace WHERE id = $1 AND deleted_at IS NULL;

-- name: GetWorkspaceBySlug :one
SELECT * FROM workspace WHERE slug = $1 AND deleted_at IS NULL;

-- 跨租户枚举不在本期能力内：ListWorkspaces 只回调用者自己所在空间，
-- 基于 membership 的空间列表归 MISON-9（身份/多租户）。

-- name: UpdateWorkspace :one
UPDATE workspace
SET display_name = COALESCE(sqlc.narg('display_name'), display_name),
    settings     = COALESCE(sqlc.narg('settings'), settings)
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteWorkspace :one
UPDATE workspace
SET deleted_at = now()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: CreateProject :one
INSERT INTO project (id, workspace_id, name, slug, visibility, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetProject :one
SELECT * FROM project
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: GetProjectBySlug :one
SELECT * FROM project
WHERE workspace_id = $1 AND slug = $2 AND deleted_at IS NULL;

-- name: ListProjects :many
-- 可见性收紧（MISON-14）：private 项目只对 project_member 与 admin_bypass
-- （workspace owner/admin，服务层回填）可见；viewer_* 传调用者身份。
SELECT * FROM project p
WHERE p.workspace_id = $1 AND p.deleted_at IS NULL
  AND (p.visibility = 'workspace'
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = p.workspace_id AND pm.project_id = p.id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
ORDER BY p.created_at
LIMIT $2 OFFSET $3;

-- name: UpdateProject :one
-- MISON-39 返修：verifier_agent_id 用 set_verifier 显式开关——不传=不动，
-- 传 true + 值=设置，传 true + NULL=清除（COALESCE 表达不了"置空"）。
UPDATE project
SET name       = COALESCE(sqlc.narg('name'), name),
    visibility = COALESCE(sqlc.narg('visibility'), visibility),
    verifier_agent_id = CASE WHEN sqlc.narg('set_verifier')::bool IS TRUE
                             THEN sqlc.narg('verifier_agent_id')
                             ELSE verifier_agent_id END
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteProject :one
UPDATE project
SET deleted_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;
