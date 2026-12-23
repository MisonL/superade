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
SELECT * FROM project
WHERE workspace_id = $1 AND deleted_at IS NULL
ORDER BY created_at
LIMIT $2 OFFSET $3;

-- name: UpdateProject :one
UPDATE project
SET name       = COALESCE(sqlc.narg('name'), name),
    visibility = COALESCE(sqlc.narg('visibility'), visibility)
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteProject :one
UPDATE project
SET deleted_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;
