-- refresh 会话（0002）。token_hash = sha256(明文 token)；明文不落库。
-- 旋转：每次 refresh 撤旧发新、family 保持；family 内发现已撤销 token 被重放 => 整族撤销。

-- name: CreateAuthSession :one
INSERT INTO auth_session (id, user_id, family, token_hash, expires_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetAuthSessionByTokenHash :one
SELECT * FROM auth_session WHERE token_hash = $1;

-- name: RevokeAuthSession :exec
UPDATE auth_session SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: RevokeAuthSessionFamily :exec
UPDATE auth_session SET revoked_at = now()
WHERE family = $1 AND revoked_at IS NULL;
