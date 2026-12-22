-- name: GetWorkspace :one
SELECT * FROM workspace
WHERE id = $1 AND deleted_at IS NULL;

-- name: GetWorkspaceBySlug :one
SELECT * FROM workspace
WHERE slug = $1 AND deleted_at IS NULL;

-- name: CreateWorkspace :one
INSERT INTO workspace (id, slug, display_name)
VALUES ($1, $2, $3)
RETURNING *;

-- name: ListWorkspaces :many
SELECT * FROM workspace
WHERE deleted_at IS NULL
ORDER BY created_at;
