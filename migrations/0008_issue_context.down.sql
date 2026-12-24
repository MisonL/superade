-- 0008 回滚（顺序与 up 相反：先撤索引与约束，再删新列）。
DROP INDEX IF EXISTS issue_context_workspace_idx;
ALTER TABLE issue_context DROP CONSTRAINT issue_context_workspace_fk;
ALTER TABLE issue_context DROP CONSTRAINT issue_context_state_object;
ALTER TABLE issue_context DROP CONSTRAINT issue_context_updated_by_type;
ALTER TABLE issue_context DROP CONSTRAINT issue_context_revision_positive;
ALTER TABLE issue_context DROP COLUMN updated_by;
ALTER TABLE issue_context DROP COLUMN updated_by_type;
