-- 回滚：恢复 (run_id, seq) 主键。同一 run 上 daemon 与 server 两路同 seq 的行
-- 会冲突，保留 daemon 转录（业务事件本体），删除与之撞号的 server 注入行。
-- 这是一次有数据损失的降级回滚，回滚前应先导出 run_event。

DELETE FROM run_event e
WHERE e.src = 'server' AND EXISTS (
  SELECT 1 FROM run_event d
  WHERE d.run_id = e.run_id AND d.seq = e.seq AND d.src = 'daemon'
);

ALTER TABLE run_event DROP CONSTRAINT run_event_pkey;
ALTER TABLE run_event ADD PRIMARY KEY (run_id, seq);
ALTER TABLE run_event DROP CONSTRAINT run_event_src_check;
ALTER TABLE run_event DROP COLUMN src;
