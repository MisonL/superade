-- 0009 回滚（顺序与 up 相反）：先撤核验附表与索引，再删 run_usage 的两个新增列。
DROP INDEX IF EXISTS idx_run_cost_check_checked;
DROP INDEX IF EXISTS idx_run_cost_check_ws_status;
DROP TABLE IF EXISTS run_cost_check;
ALTER TABLE run_usage DROP COLUMN provider_id;
ALTER TABLE run_usage DROP COLUMN cache_read_tok;
