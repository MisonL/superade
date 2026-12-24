-- MISON-27（M5-J）：run 回放时间线的读路径。
-- transcript 端点（ListRunEvents，按落库时间分页）保持兼容不动；replay 需要
-- "流内序"，两条 src 各自按 seq 取回，服务端再按 (created_at, src, seq) 归并——
-- 断线重放迟到的旧 seq 会回到它在流里的位置，而不是按到达时间插到尾后。

-- name: ListRunEventsForReplay :many
-- 带 workspace join：run_event 无租户列，靠 run 守边界（与 ListRunEvents 同法）。
SELECT re.* FROM run_event re
JOIN run r ON r.id = re.run_id
WHERE r.workspace_id = $1 AND re.run_id = $2
ORDER BY re.src, re.seq
LIMIT $3;

-- name: ListRunAuditEvents :many
-- 事件脊柱里挂在该 run 上的节点（迁移/阻塞/租约回收/围栏拒绝/人工旁路等），
-- 供回放打标记。seq 升序即链序；(workspace_id, run_id, seq) 部分索引（0011）覆盖。
SELECT * FROM event
WHERE workspace_id = $1 AND run_id = $2
ORDER BY seq
LIMIT $3;
