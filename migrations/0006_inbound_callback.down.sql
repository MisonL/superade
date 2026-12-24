-- 0006 的逆操作。
DROP INDEX IF EXISTS pending_claim_pending_uk;
ALTER TABLE repo_webhook DROP CONSTRAINT IF EXISTS repo_webhook_repo_uk;
