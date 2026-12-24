-- 0007 down：与 up 逐对象配平（迁移往返测试 up→down→up 要求可重复执行）。
-- budget 上的两个部分唯一索引随 DROP TABLE 走；budget_alert 先删（budget 的 FK 引用方）；
-- run_ws_created_idx 挂在保留表 run 上，必须显式删。
DROP INDEX IF EXISTS run_ws_created_idx;
DROP TABLE IF EXISTS budget_alert;
DROP TABLE IF EXISTS budget;
