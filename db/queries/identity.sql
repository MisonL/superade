-- name: CreateUser :one
INSERT INTO users (id, email, name)
VALUES ($1, $2, $3)
RETURNING *;

-- name: GetUser :one
SELECT * FROM users WHERE id = $1;

-- name: GetUserByEmail :one
SELECT * FROM users WHERE email = $1;

-- name: CreateMembership :one
INSERT INTO membership (id, workspace_id, user_id, role)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetMembership :one
SELECT * FROM membership
WHERE workspace_id = $1 AND user_id = $2;

-- name: ListMembershipsByWorkspace :many
SELECT * FROM membership
WHERE workspace_id = $1
ORDER BY created_at;

-- name: CreateInvitation :one
INSERT INTO invitation (id, workspace_id, email, role, token)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetInvitationByToken :one
SELECT * FROM invitation WHERE token = $1;

-- name: UpdateInvitationStatus :one
UPDATE invitation
SET status = $2
WHERE id = $1
RETURNING *;
