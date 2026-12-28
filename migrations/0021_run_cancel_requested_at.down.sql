-- MISON-51 down：摘掉 run.cancel_requested_at。
ALTER TABLE run DROP COLUMN IF EXISTS cancel_requested_at;
