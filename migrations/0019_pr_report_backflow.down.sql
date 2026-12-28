-- MISON-43 down：回滚 0019。先删读回队列表（引用 repo 行），再摘 pr_ref 新列。
DROP INDEX IF EXISTS pr_sync_job_due_idx;
DROP INDEX IF EXISTS pr_sync_job_repo_pending;
DROP TABLE IF EXISTS pr_sync_job;

ALTER TABLE pr_ref
  DROP COLUMN IF EXISTS synced_at,
  DROP COLUMN IF EXISTS gate_request_due,
  DROP COLUMN IF EXISTS merge_status,
  DROP COLUMN IF EXISTS ci_state,
  DROP COLUMN IF EXISTS source;
