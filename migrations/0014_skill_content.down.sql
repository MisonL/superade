-- 0014 回滚（expand/contract：先撤索引与约束，再删新列）。
-- skill 表本身保留（0001 建表不属于本迁移）。
DROP INDEX IF EXISTS agent_skill_binding_agent_idx;
ALTER TABLE skill DROP CONSTRAINT skill_created_by_type;
ALTER TABLE skill DROP COLUMN deleted_at;
ALTER TABLE skill DROP COLUMN updated_at;
ALTER TABLE skill DROP COLUMN created_at;
ALTER TABLE skill DROP COLUMN created_by;
ALTER TABLE skill DROP COLUMN created_by_type;
ALTER TABLE skill DROP COLUMN visibility;
ALTER TABLE skill DROP COLUMN content;
ALTER TABLE skill DROP COLUMN description;
