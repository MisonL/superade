-- 与 0013 up 严格互逆：先删索引再删列（可执行 down，CI 迁移往返覆盖）。

DROP INDEX IF EXISTS external_identity_user_idx;
DROP INDEX IF EXISTS pending_claim_ws_created_idx;

ALTER TABLE pending_claim DROP COLUMN IF EXISTS claimed_at;
ALTER TABLE pending_claim DROP COLUMN IF EXISTS claimed_by;
