-- MISON-45 回滚：删除受信标记列。读侧（证据核验/分级/合并门）回到不区分受信源的
-- 行为；列无消费方残留（sqlc 生成代码随本迁移一并回退）。
ALTER TABLE repo DROP COLUMN IF EXISTS evidence_trusted;
