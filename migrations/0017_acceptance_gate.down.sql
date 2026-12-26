-- MISON-39 down：回滚 0017。先删请求表（引用 pr_ref 行），再摘 pr_ref 判定快照列。
DROP INDEX IF EXISTS gate_request_ws_pr;
DROP INDEX IF EXISTS gate_request_pending_once;
DROP TABLE IF EXISTS gate_review_request;
ALTER TABLE pr_ref
  DROP COLUMN IF EXISTS gate_classified_at,
  DROP COLUMN IF EXISTS gate_categories,
  DROP COLUMN IF EXISTS gate_class;
