-- MISON-12（M4-F）：入站回调三件要的落地前提。
-- repo_webhook 每仓一条（verify 自动配 webhook 需要幂等 upsert）；pending_claim
-- 同一外部身份只允许一条 pending（重复事件不得堆认领行）。

ALTER TABLE repo_webhook ADD CONSTRAINT repo_webhook_repo_uk UNIQUE (repo_id);

CREATE UNIQUE INDEX pending_claim_pending_uk
  ON pending_claim (workspace_id, provider, external_user_id)
  WHERE status = 'pending';
