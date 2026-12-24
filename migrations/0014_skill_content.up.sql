-- MISON-33（M3-D）· Skills 最简可用（SPEC-P1-02 §10「P1 Should 最简可先只 skill+agent_skill_binding」）。
-- 在 0001 建好但零引用的 skill 表上做 expand（SPEC-P1-02 §0 迁移规矩）：
--   - description/content：技能正文与一句话说明，run 注入读 content；
--   - visibility/created_by*：空间内可见性沿用 agent 同一规则（workspace|private，
--     private 仅创建者/workspace admin 可编辑），创建者两列用于该判定；
--   - created_at/updated_at/deleted_at：补齐 §0 全局约定（所有业务表带时间戳、软删）；
--   - revision 沿用 0001：PATCH 实际改动时 +1，run 注入记录所用 revision 便于留痕。
-- 完整 Skills 生态（Marketplace/版本分发/跨空间共享/依赖图）属 P2，不在本迁移。
-- 编号按 MISON-6 分工表预留（0014 = MISON-33），不顺延。

ALTER TABLE skill
  ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE skill
  ADD COLUMN content TEXT NOT NULL DEFAULT '';
ALTER TABLE skill
  ADD COLUMN visibility TEXT NOT NULL DEFAULT 'workspace'
    CHECK (visibility IN ('workspace','private'));
ALTER TABLE skill
  ADD COLUMN created_by_type TEXT;
ALTER TABLE skill
  ADD COLUMN created_by TEXT;
ALTER TABLE skill
  ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE skill
  ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE skill
  ADD COLUMN deleted_at TIMESTAMPTZ;

ALTER TABLE skill
  ADD CONSTRAINT skill_created_by_type CHECK (created_by_type IS NULL OR created_by_type IN ('user','agent','system'));

-- 绑定读取按 (workspace_id, agent_id) 整组取（run 注入与 GET 绑定同一形态）。
CREATE INDEX agent_skill_binding_agent_idx ON agent_skill_binding (workspace_id, agent_id);
