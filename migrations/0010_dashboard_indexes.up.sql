-- MISON-26（M5-I）：只为看板三视图聚合加索引，不改任何语义（0010 按分工表预留）。
--
-- 看板读形状（dashboard.sql 的 ListDashboardRuns）：
--   WHERE workspace_id = $1 AND state IN (三视图状态集) ORDER BY created_at DESC LIMIT 200
-- idx_run_ws_state 只覆盖状态过滤、idx_run_ws_created 只覆盖排序，两者都命中一半时
-- 计划器在历史 run 多的空间里退化为"位图取全部非终态行 + top-k 排序"。与查询谓词
-- 逐字一致的部分索引让三视图读直接走 (workspace_id, created_at DESC) 的有序扫描，
-- 状态集在索引构建时就被过滤掉，凑够 LIMIT 即停。
-- 分组维度（by_agent/by_member）与阻塞归因读的都是本查询带回的行，不再触新表，
-- run_usage / run_cost_check / issue_context 的联接键都有主键或既有索引，不重复建。
CREATE INDEX idx_run_dashboard_states ON run (workspace_id, created_at DESC)
  WHERE state IN ('queued','deferred','claimed','preparing','working','interrupted','cancelling','orphaned','review','blocked');
