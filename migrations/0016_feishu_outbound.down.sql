-- MISON-36 down：回滚 0016（先删索引指向的表即可级联，索引显式删除保持可读）。
DROP INDEX IF EXISTS feishu_outbound_ws_idx;
DROP INDEX IF EXISTS feishu_outbound_due_idx;
DROP TABLE IF EXISTS feishu_outbound;
