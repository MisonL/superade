-- run / lease / run_event 的领域查询（MISON-8：入队 + 状态机 + 租约 CAS）。

-- name: CreateRun :one
INSERT INTO run (
  id, workspace_id, issue_id, agent_id, runtime_id, unit_id, trigger_comment_id,
  state, attempt, max_attempts, ci_mode, idempotency_key, defer_reason, scheduled_at
)
VALUES (
  $1, $2, $3, $4, sqlc.narg('runtime_id'), sqlc.narg('unit_id'), sqlc.narg('trigger_comment_id'),
  $5, $6, $7, $8, $9, sqlc.narg('defer_reason'), sqlc.narg('scheduled_at')
)
RETURNING *;

-- name: GetRun :one
SELECT * FROM run WHERE workspace_id = $1 AND id = $2;

-- name: GetRunForUpdate :one
-- 状态迁移必须先锁行：并发双写时第二条迁移读到的是已提交的旧状态，CAS 才能判失败。
SELECT * FROM run WHERE workspace_id = $1 AND id = $2 FOR UPDATE;

-- name: GetRunByIdempotencyKey :one
SELECT * FROM run
WHERE workspace_id = $1 AND idempotency_key = $2;

-- name: ListRunsByIssue :many
SELECT * FROM run
WHERE workspace_id = $1 AND issue_id = $2
ORDER BY created_at;

-- name: ListRuns :many
-- 可见性收紧（MISON-14）：run 的 issue 挂在私有项目下时，仅
-- admin_bypass（workspace owner/admin）、project_member、以及 run 自己的执行
-- agent（agent_self_id）可见；其余调用者按不存在处理。
SELECT r.* FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
WHERE r.workspace_id = $1
  AND (sqlc.narg('agent_id')::text IS NULL OR r.agent_id = sqlc.narg('agent_id'))
  AND (sqlc.narg('issue_id')::text IS NULL OR r.issue_id = sqlc.narg('issue_id'))
  AND (sqlc.narg('only_active')::bool IS NOT TRUE
       OR r.state NOT IN ('merged','cancelled','coalesced')
       OR (r.state = 'failed' AND r.attempt < r.max_attempts))
  AND (i.project_id IS NULL
       OR (sqlc.narg('agent_self_id')::text IS NOT NULL AND r.agent_id = sqlc.narg('agent_self_id'))
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = r.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = r.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
ORDER BY r.created_at DESC
LIMIT $2 OFFSET $3;

-- name: CountActiveRunsByAgentIssue :one
-- 不变量：同 agent 同 issue 串行。入队前检查是否已有未终态 run。
SELECT count(*) FROM run
WHERE workspace_id = $1 AND agent_id = $2 AND issue_id = $3
  AND state NOT IN ('merged','cancelled','coalesced')
  AND NOT (state = 'failed' AND attempt >= max_attempts);

-- name: GetActiveRunByAgentIssue :one
SELECT * FROM run
WHERE workspace_id = $1 AND agent_id = $2 AND issue_id = $3
  AND state NOT IN ('merged','cancelled','coalesced')
  AND NOT (state = 'failed' AND attempt >= max_attempts)
ORDER BY created_at DESC
LIMIT 1;

-- name: TransitionRunState :one
-- 状态机落库：WHERE 带旧状态，0 行返回即迁移未成立（并发/非法）。
UPDATE run
SET state = $4,
    updated_at = now(),
    last_error_code = COALESCE(sqlc.narg('last_error_code'), last_error_code),
    defer_reason    = COALESCE(sqlc.narg('defer_reason'), defer_reason),
    head_sha        = COALESCE(sqlc.narg('head_sha'), head_sha),
    evidence        = COALESCE(sqlc.narg('evidence'), evidence),
    evidence_head_sha = COALESCE(sqlc.narg('evidence_head_sha'), evidence_head_sha),
    evidence_verified_by = COALESCE(sqlc.narg('evidence_verified_by'), evidence_verified_by),
    review_requested_at = COALESCE(sqlc.narg('review_requested_at'), review_requested_at),
    started_at      = COALESCE(sqlc.narg('started_at'), started_at),
    ended_at        = COALESCE(sqlc.narg('ended_at'), ended_at),
    attempt         = COALESCE(sqlc.narg('attempt'), attempt),
    next_attempt_at = COALESCE(sqlc.narg('next_attempt_at'), next_attempt_at),
    runtime_id      = COALESCE(sqlc.narg('runtime_id'), runtime_id),
    cancel_requested_at = COALESCE(sqlc.narg('cancel_requested_at'), cancel_requested_at)
WHERE workspace_id = $1 AND id = $2 AND state = $3
RETURNING *;

-- name: AppendRunEvent :one
-- 服务端注入（live_note）写 server 序列；daemon 事件走 InsertDaemonRunEvent。
-- attempt 由调用方盖写侧定号码（MISON-49：本事务已持有 run 行）。
INSERT INTO run_event (run_id, seq, kind, payload, src, attempt)
VALUES ($1, $2, $3, $4, 'server', $5)
RETURNING *;

-- name: GetRunAttempt :one
-- appendServerEventTx 只有 run_id：盖 attempt 前读当时生效的轮次。
-- 租户边界由调用方保证（都持同事务内已校验的 run 行），这里与 run_event 写入
-- 同款只按 id 取。
SELECT attempt FROM run WHERE id = $1;

-- name: InsertDaemonRunEvent :one
-- daemon 转录上报：(run_id, seq, src) 主键即重放去重键。0 行（ErrNoRows）表示
-- 该 seq 已入库 —— 断线重放的正常路径，不算错误，用量等副作用不得二次应用。
-- attempt 取写入时 run.attempt（MISON-49）。
INSERT INTO run_event (run_id, seq, kind, payload, src, attempt)
VALUES ($1, $2, $3, $4, 'daemon', $5)
ON CONFLICT (run_id, seq, src) DO NOTHING
RETURNING *;

-- name: ListRunEvents :many
-- 带 workspace 过滤：run_event 本身不带 workspace_id，靠 join run 守住租户边界。
-- daemon 与 server 各有一条 seq 链（见 0004），转录按落库时间合并。
SELECT re.* FROM run_event re
JOIN run r ON r.id = re.run_id
WHERE r.workspace_id = $1 AND re.run_id = $2
ORDER BY re.created_at, re.src, re.seq
LIMIT $3 OFFSET $4;

-- 租约：SPEC-P1-03 §2 的 CAS 目标是 lease 表，epoch 单调，旧 epoch 拒绝（fencing）。

-- name: AcquireLease :one
-- 首次认领：run 上无租约行时插入 epoch=1；已有行（含过期）走 ReacquireLease 递增 epoch。
INSERT INTO lease (run_id, workspace_id, runtime_id, token, epoch, expires_at)
VALUES ($1, $2, $3, $4, 1, $5)
ON CONFLICT (run_id) DO NOTHING
RETURNING *;

-- name: ReacquireLease :one
-- 抢占过期租约：只有 expires_at <= now() 才成立，epoch 单调 +1。
UPDATE lease
SET epoch = epoch + 1,
    runtime_id = sqlc.arg('new_runtime_id'),
    token = sqlc.arg('new_token'),
    expires_at = sqlc.arg('new_expires_at')
WHERE run_id = sqlc.arg('run_id') AND expires_at <= sqlc.arg('now')
RETURNING *;

-- name: RenewLease :one
-- 续租：epoch 必须匹配且未过期；旧 epoch（被抢过租的 daemon）0 行 → fencing 拒绝。
UPDATE lease
SET expires_at = sqlc.arg('new_expires_at')
WHERE run_id = sqlc.arg('run_id')
  AND epoch = sqlc.arg('epoch')::bigint
  AND runtime_id = sqlc.arg('runtime_id')
  AND expires_at > sqlc.arg('now')
RETURNING *;

-- name: GetLease :one
SELECT * FROM lease WHERE run_id = $1;

-- name: ReleaseLease :exec
-- 释放不删行：保留 epoch，让重新认领走 ReacquireLease 递增。删行的话新租约又回到
-- epoch=1，断线的旧 daemon 拿旧代次就能冒充在任持有者，SPEC-P1-03 §7 的 fencing 失效。
UPDATE lease SET expires_at = sqlc.arg('now')
WHERE run_id = sqlc.arg('run_id') AND epoch = sqlc.arg('epoch')::bigint;

-- name: ExpireLeases :many
-- 租约过期回收：返回需要按状态机回收的 run（Claimed/Preparing → Queued，Working → Orphaned）。
SELECT r.id, r.workspace_id, r.state
FROM lease l
JOIN run r ON r.id = l.run_id
WHERE l.workspace_id = $1 AND l.expires_at <= $2
  -- 只看在占用态的 run：已释放的租约行会长期留着（见 ReleaseLease），
  -- 不过滤会让每次回收都重扫历史租约。
  -- cancelling 不在这里（MISON-51）：它的收口交给 ListLeaselessCancellingRuns 的
  -- ack 窗口扫尾——租约到点不等于 daemon 收不完进程树（fenceEpochOnly 明确迟到 ack
  -- 仍有效），按"进入 cancelling 的时刻 + 窗口"判定才不会把有效 ack 抢在前面，
  -- 也不会像旧的 lease_expired 直收那样丢掉原始取消意图的来源与收口留痕。
  AND r.state IN ('claimed', 'preparing', 'working', 'interrupted')
FOR UPDATE OF l;

-- name: ListLeaselessCancellingRuns :many
-- MISON-51：无 live 租约的 cancelling run（ack 超时扫尾的候选集）。这些 run 的取消
-- 意图不会再等到 daemon 回执（orphaned 被取消、持有者换机/改名后不再回连等），
-- 由 RecoverExpiredLeases 同入口按 cancel_requested_at 的窗口收口。锚点为空的行
-- （迁移前入态且回填失败的老数据）由扫尾逻辑退回 updated_at，不静默漏掉。
SELECT r.* FROM run r
WHERE r.workspace_id = $1
  AND r.state = 'cancelling'
  AND NOT EXISTS (
    SELECT 1 FROM lease l WHERE l.run_id = r.id AND l.expires_at > $2
  )
ORDER BY COALESCE(r.cancel_requested_at, r.updated_at)
LIMIT $3;

-- name: NextRunEventSeq :one
-- 服务端注入序列（live_note 等），只数 src='server' 的行；daemon 序列由 daemon 自管。
SELECT (COALESCE(MAX(seq), 0) + 1)::bigint FROM run_event WHERE run_id = $1 AND src = 'server';

-- name: MaxDaemonRunEventSeq :one
-- run.attach 应答用：服务端已持久化的最大 daemon seq，daemon 据此裁剪重放队列。
SELECT COALESCE(MAX(seq), 0)::bigint FROM run_event WHERE run_id = $1 AND src = 'daemon';

-- name: ApplyRunUsage :one
-- 计费只在 InsertDaemonRunEvent 真正插入新行后同事务执行：重放的 usage 事件
-- 不会走到这里，杜绝断线重放重复计费（SPEC-P1-03 §2）。多次上报按累加合并
-- （resume 续跑会分多段报告用量）。
-- MISON-23：补 cache_read_tok（核验按 price_cache_read 重算的数据源，daemon 早已上报
-- 却从未落库）与 provider_id（归因到具体 BYO 供应商）。cost_microusd 仍是 daemon 上报值，
-- 服务端不在此改写它——核验结果单独进 run_cost_check，对账口径见 model_cost.sql。
INSERT INTO run_usage (run_id, model, in_tok, out_tok, cache_read_tok, provider_id, cost_microusd, unknown_cost)
VALUES ($1, sqlc.narg('model'), $2, $3, $4, sqlc.narg('provider_id'), sqlc.narg('cost_microusd'), $5)
ON CONFLICT (run_id) DO UPDATE SET
  in_tok = run_usage.in_tok + EXCLUDED.in_tok,
  out_tok = run_usage.out_tok + EXCLUDED.out_tok,
  cache_read_tok = run_usage.cache_read_tok + EXCLUDED.cache_read_tok,
  model = COALESCE(EXCLUDED.model, run_usage.model),
  provider_id = COALESCE(EXCLUDED.provider_id, run_usage.provider_id),
  cost_microusd = COALESCE(run_usage.cost_microusd, 0) + COALESCE(EXCLUDED.cost_microusd, 0),
  unknown_cost = run_usage.unknown_cost OR EXCLUDED.unknown_cost
RETURNING *;

-- name: SetRunEvidenceOverride :one
UPDATE run
SET evidence_verified_by = 'human_override',
    evidence_head_sha = COALESCE($3, evidence_head_sha),
    updated_at = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: ListOfferableRuns :many
-- WS 认领 offer 用：绑定在该 runtime 上的 agent 的 queued run（先进先出）。
SELECT r.* FROM run r
JOIN agent a ON a.workspace_id = r.workspace_id AND a.id = r.agent_id
WHERE r.workspace_id = $1 AND a.runtime_id = $2 AND r.state = 'queued'
  AND a.deleted_at IS NULL
ORDER BY r.created_at
LIMIT $3;

-- name: GetRunUsage :one
-- 读单 run 的累计用量（验收/测试与后续计费展示用）。
SELECT * FROM run_usage WHERE run_id = $1;

-- name: ListRunsWithPendingControl :many
-- 重连补投用（MISON-41）：该 agent 名下仍待执行控制意图的 run（取消中 / 已中断）。
SELECT * FROM run
WHERE workspace_id = $1 AND agent_id = $2 AND state IN ('cancelling', 'interrupted')
ORDER BY updated_at;

-- name: LatestRunEventByKind :one
-- 取某类事件的最新一条（重连补投时回读原始控制意图的 request_id / source / reason）。
SELECT * FROM run_event WHERE run_id = $1 AND kind = $2 ORDER BY seq DESC LIMIT 1;

-- name: ListRunEventChunkRows :many
-- 分块留痕完整性核验（MISON-41 返修 F8）：run 收尾时把带 chunk 头的事件读回来，核
-- count 是否齐、送到的正文与自报 kept_sha256 是否一致。只取 jsonb 里确有 chunk 对象
-- 的行，不把整条转录搬进内存。带上 src：核验按 (src, seq) 的连续性切分同一场分块
-- （返修 N3），跨流的同名块不能并成一组。
SELECT re.src, re.seq, re.kind, re.payload FROM run_event re
WHERE re.run_id = $1 AND jsonb_typeof(re.payload -> 'chunk') = 'object'
ORDER BY re.src, re.seq;

-- name: UpdateLeaseRuntime :exec
-- MISON-47（评审返修 F3）：user/system 经迁移改绑 run 的 runtime 时，同步租约行的
-- 持有者——fence 的 runtime 维度比 lease 行、改绑判定比 run 行，两行保持同源，
-- 免得 daemon 按原 runtime 上报被围栏误杀、要等 TTL 收成 orphaned 才恢复。
UPDATE lease SET runtime_id = $2 WHERE run_id = $1;
