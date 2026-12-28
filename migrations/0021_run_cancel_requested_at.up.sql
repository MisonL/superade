-- MISON-51：无 live 租约的 cancelling 的 ack 超时扫尾。
-- expand-only：run 加一个可空列 cancel_requested_at——run 进入 cancelling 的时刻。
-- 它是扫尾的计时锚点，与租约无关：orphaned 被取消、持有者换机后不再回连这类
-- run 的取消意图没有（有效的）租约倒计时可依赖，需要一个独立的 ack 窗口。
-- 回填：已在 cancelling 的历史行按最新 cancel_requested 事件的 created_at 落锚，
-- 没有意图事件的老行退回 updated_at（进入该状态的最后时刻），不留扫不到的死角。
-- down 完整回滚。
ALTER TABLE run ADD COLUMN cancel_requested_at TIMESTAMPTZ;

UPDATE run
SET cancel_requested_at = COALESCE(
      (SELECT max(e.created_at) FROM run_event e
        WHERE e.run_id = run.id AND e.kind = 'cancel_requested'),
      run.updated_at)
WHERE run.state = 'cancelling';
