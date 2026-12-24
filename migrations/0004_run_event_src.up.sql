-- MISON-10：run_event 的 seq 空间按来源分区。
-- daemon 上报的转录事件以 (run_id, seq) 为幂等重放键（SPEC-P1-03 §2 断线续传 seq+ack）；
-- 服务端注入的 live_note 也在本表。两个写入方各自计数时 seq 会相撞，撞上的 daemon
-- 事件若被当成"重放"吞掉就是静默丢数据。加 src 分区后各自的 seq 空间独立，
-- daemon 的重放去重键恢复为全局唯一。

ALTER TABLE run_event ADD COLUMN src TEXT NOT NULL DEFAULT 'daemon'
  CHECK (src IN ('daemon','server'));

-- 既有行只可能是服务端注入的 live_note（daemon 通道本 issue 才落地）。
UPDATE run_event SET src = 'server' WHERE kind = 'live_note';

ALTER TABLE run_event DROP CONSTRAINT run_event_pkey;
ALTER TABLE run_event ADD PRIMARY KEY (run_id, seq, src);
