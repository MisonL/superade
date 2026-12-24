-- MISON-27（M5-J）：run 回放支撑 + 中文全文搜索最简（SPEC-P1-01 §4 Should「中文全文搜索
-- 最简（生成列）」）。编号按 MISON-5 分工表预留（0011 归 MISON-27）。
--
-- ── 搜索列：pg_trgm 还是 to_tsvector('simple')？──
-- 二选一，本迁移取 pg_trgm。取舍（用 PG17 实测核过，见 issue 评论的执行计划摘要）：
--   * PG 默认分词器把连续 CJK 视为一个词："中文全文搜索" 在 to_tsvector('simple') 下
--     是一个整串 lexeme，查"全文搜索"这种子串完全不命中——中文场景等于没搜索，除非
--     引入分词扩展（zhparser 等，非 PG 自带，私有部署带不动，放弃）。
--   * pg_trgm 按字符三元组建索引：ILIKE '%子串%' 对中文子串、英文词、混排都成立，
--     且扩展随 PostgreSQL 自带（contrib），私有部署零额外依赖。
--   * 代价（诚实记账）：索引比 btree 大；纯标点/超短模式退化为全索引扫+recheck（语义
--     仍正确）；相似度排序对每条命中行现算。P1 表量级（十万行内）可接受。
--   * 语义搜索明确不做（SPEC §2 后置 P2）。
-- search_text 用 STORED 生成列（SPEC 点名的机制）：表达式随列自动维护，无触发器、
-- 无旁路写脏的可能；初始回填由 ALTER 的重写完成。本文件全部 DDL 带 IF NOT EXISTS，
-- 二次执行只出 NOTICE 不报错（可重入）。将来单表大到不能在一条事务里重写时，按
-- 「普通列 + 分批 UPDATE 回填 + 建索引 + 换生成列」的在线路径重做，模式注释留在这里。
-- 扩展装在 public 并显式限定：扩展是库级单例，多 schema 场景（集成测试按 schema 隔离、
-- 私有部署分 schema 应用）若让它随机落在会话 search_path 的某个 schema 里，别的会话
-- 就解析不到 gin_trgm_ops。部署前提：执行迁移的会话 search_path 含 public（PG 默认即含）。
-- 并发防护：CREATE EXTENSION IF NOT EXISTS 的检查不原子（并发的 `go test ./...` 多包
-- 同时迁移会撞 pg_extension_name_index 唯一键）。DO 块里的异常走保存点回滚：并发插入
-- 会先等对方事务出锁——对方提交则我们收 23505 后视为成功（扩展已在且可见），对方回滚
-- 则我们这次创建成功。
DO $$
BEGIN
  CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;
EXCEPTION WHEN duplicate_object OR unique_violation THEN
  NULL;
END
$$;

ALTER TABLE issue
  ADD COLUMN IF NOT EXISTS search_text TEXT
  GENERATED ALWAYS AS (lower(title || ' ' || description || ' ' || acceptance)) STORED;

CREATE INDEX IF NOT EXISTS issue_search_trgm_idx
  ON issue USING gin (search_text gin_trgm_ops);

ALTER TABLE comment
  ADD COLUMN IF NOT EXISTS search_text TEXT
  GENERATED ALWAYS AS (lower(content)) STORED;

CREATE INDEX IF NOT EXISTS comment_search_trgm_idx
  ON comment USING gin (search_text gin_trgm_ops);

-- ── 回放支撑 ──
-- GET /runs/{id}/replay 要把事件脊柱（event 表）里该 run 的迁移/阻塞/租约/评审/围栏
-- 拒绝节点并入时间线。event 现有 idx_event_ws_ts 按 (workspace_id, ts)，按 run 取是
-- 全 ws 扫，补一条 (workspace_id, run_id, seq)——run_id 可空，NULL 不入索引，天然只
-- 覆盖挂 run 的行。
CREATE INDEX IF NOT EXISTS event_ws_run_idx
  ON event (workspace_id, run_id, seq)
  WHERE run_id IS NOT NULL;
