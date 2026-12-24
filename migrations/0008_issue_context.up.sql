-- MISON-22（M5-G）· Must#13 回填：把 0001 建好但零引用的 issue_context 收成可用的结构化状态。
-- 口径（SPEC-P1-01 §5「上下文」、SPEC-P1-03 §1）：
--   - 一个 issue 一行当前态，revision 单调递增，PATCH 以 expected_revision 乐观并发；
--     历史轨迹由事件脊柱承担（每次实际写入同事务追加 issue_context.update），
--     故不另建 revision 表——SPEC-P1-02 §5 的 version 语义在这里落在 revision 列上。
--   - state 只接受服务层 allowlist 的结构化字段；库侧钉住"必须是 JSON 对象"，
--     防止绕过服务层塞进整段自由文本。
-- 编号按 MISON-5 分工表预留（0007 归 MISON-18），此处不顺延。
-- 存量：0001 之后没有任何代码写过这张表（db/queries 里无引用），所以这些约束不会在既有
-- 数据上校验失败，本迁移不带回填。open_questions.id 唯一性等服务层新加的口径同样不回填：
-- 收紧前没有已发布版本产生过违反它的数据（本迁移与该校验同批落地），若将来在已发布
-- 分支上再收紧，必须另带回滚安全的去重步骤。

ALTER TABLE issue_context ADD COLUMN updated_by_type TEXT;
ALTER TABLE issue_context ADD COLUMN updated_by TEXT;

ALTER TABLE issue_context
  ADD CONSTRAINT issue_context_revision_positive CHECK (revision >= 1);

ALTER TABLE issue_context
  ADD CONSTRAINT issue_context_updated_by_type CHECK (updated_by_type IN ('user','agent','system'));

ALTER TABLE issue_context
  ADD CONSTRAINT issue_context_state_object CHECK (jsonb_typeof(state) = 'object');

-- 跨租户纵深防御：状态行的 workspace 必须真实存在（与 0001 其余租户表同一条规矩）。
ALTER TABLE issue_context
  ADD CONSTRAINT issue_context_workspace_fk FOREIGN KEY (workspace_id) REFERENCES workspace(id);

-- 读取按 (workspace_id, issue_id) 走；issue_id 是主键，这个索引服务列表与治理扫描。
CREATE INDEX issue_context_workspace_idx ON issue_context (workspace_id, issue_id);
