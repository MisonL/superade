-- 0005 的逆操作：只回滚本迁移新增的列与索引。

DROP INDEX IF EXISTS idx_pr_ref_ws_run;
ALTER TABLE pr_ref
  DROP COLUMN IF EXISTS head_sha_verified,
  DROP COLUMN IF EXISTS merged_by,
  DROP COLUMN IF EXISTS merged_at,
  DROP COLUMN IF EXISTS run_id;

DROP INDEX IF EXISTS idx_workspace_unit_ws_status;
DROP INDEX IF EXISTS idx_workspace_unit_ws_run;
ALTER TABLE workspace_unit
  DROP COLUMN IF EXISTS recycled_at,
  DROP COLUMN IF EXISTS last_active_at,
  DROP COLUMN IF EXISTS repo_id,
  DROP COLUMN IF EXISTS run_id;

ALTER TABLE workspace_unit DROP CONSTRAINT IF EXISTS workspace_unit_kind_chk;
UPDATE workspace_unit SET kind = 'agent_task' WHERE kind IN ('worktree','checkout','env');
ALTER TABLE workspace_unit ADD CONSTRAINT workspace_unit_kind_check
  CHECK (kind IN ('agent_task','chat','manual'));
