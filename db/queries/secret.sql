-- 信封加密最小集（SPEC-P1-03 §9：密钥只存 secret_ref + 信封加密）。
-- key 材料在 keystore（文件/环境变量），encryption_key 表只存版本元数据。

-- name: CreateEncryptionKey :one
INSERT INTO encryption_key (id, provider, key_version, alg, active)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider, key_version) DO NOTHING
RETURNING *;

-- name: GetEncryptionKey :one
SELECT * FROM encryption_key WHERE provider = $1 AND key_version = $2;

-- name: CreateSecret :one
INSERT INTO secret (id, workspace_id, name, ciphertext, key_id, scope)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetSecretByID :one
SELECT * FROM secret WHERE id = $1;
