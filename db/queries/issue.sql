-- name: CreateIssue :one
INSERT INTO issue (id, workspace_id, number, title, description, status, assignee_type, assignee_id, project_id, priority)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetIssue :one
SELECT * FROM issue
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: ListIssuesByProject :many
SELECT * FROM issue
WHERE workspace_id = $1 AND project_id = $2 AND deleted_at IS NULL
ORDER BY number;

-- name: UpdateIssueStatus :one
UPDATE issue
SET status = $3, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: CreateComment :one
INSERT INTO comment (id, workspace_id, issue_id, parent_id, author_type, author_id, content)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: ListCommentsByIssue :many
SELECT * FROM comment
WHERE workspace_id = $1 AND issue_id = $2 AND deleted_at IS NULL
ORDER BY created_at;
