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
INSERT INTO invitation (id, workspace_id, email, role, token, invited_by, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetInvitationByToken :one
SELECT * FROM invitation WHERE token = $1;

-- name: UpdateInvitationStatus :one
UPDATE invitation
SET status = $2
WHERE id = $1
RETURNING *;

-- name: CountUsers :one
SELECT count(*) FROM users;

-- name: LockBootstrapAdvisory :exec
SELECT pg_advisory_xact_lock(hashtext('superade_bootstrap'));

-- name: CreateUserIfAbsent :one
INSERT INTO users (id, email, name)
VALUES ($1, $2, $3)
ON CONFLICT (email) DO NOTHING
RETURNING *;

-- name: CreateCredential :one
INSERT INTO credential (id, user_id, kind, secret_id)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetPasswordCredential :one
SELECT * FROM credential
WHERE user_id = $1 AND kind = 'password'
ORDER BY created_at DESC
LIMIT 1;

-- name: GetMembershipForUpdate :one
SELECT * FROM membership
WHERE workspace_id = $1 AND user_id = $2
FOR UPDATE;

-- name: UpsertMembership :one
INSERT INTO membership (id, workspace_id, user_id, role)
VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, user_id) DO NOTHING
RETURNING *;

-- name: UpdateMembershipRole :one
UPDATE membership SET role = $3
WHERE workspace_id = $1 AND user_id = $2
RETURNING *;

-- name: DeleteMembership :one
DELETE FROM membership
WHERE workspace_id = $1 AND user_id = $2
RETURNING id;

-- name: ListMembershipsByUser :many
SELECT * FROM membership
WHERE user_id = $1
ORDER BY created_at;

-- name: CountOwners :one
SELECT count(*) FROM membership
WHERE workspace_id = $1 AND role = 'owner';

-- name: AcceptInvitationCAS :one
UPDATE invitation SET status = 'accepted'
WHERE token = $1 AND status = 'pending'
  AND (expires_at IS NULL OR expires_at > now())
RETURNING *;

-- name: ListPendingInvitations :many
SELECT * FROM invitation
WHERE workspace_id = $1 AND status = 'pending'
ORDER BY created_at;

-- name: GetAgentInWorkspace :one
SELECT * FROM agent
WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL;

-- name: ListReachPoliciesByAgent :many
SELECT * FROM agent_reach_policy
WHERE workspace_id = $1 AND agent_id = $2;
