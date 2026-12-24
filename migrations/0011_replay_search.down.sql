-- MISON-27 down：只撤本迁移加的东西。扩展留给其他可能的 trigram 用法（DROP EXTENSION
-- 会连带别人建的索引，回滚不该动公共件）；表与数据不动。
DROP INDEX IF EXISTS comment_search_trgm_idx;
ALTER TABLE comment DROP COLUMN IF EXISTS search_text;
DROP INDEX IF EXISTS issue_search_trgm_idx;
ALTER TABLE issue DROP COLUMN IF EXISTS search_text;
DROP INDEX IF EXISTS event_ws_run_idx;
