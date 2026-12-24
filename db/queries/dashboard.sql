-- 看板三视图与成本归因（MISON-12 / SPEC-P1-01 §4-11）：只读聚合，一律 workspace 过滤。
-- 看板最小集 = 在跑（含排队/挂起）、待评审、阻塞，按人·agent 归组；成本来自 run_usage。

-- name: ListDashboardRuns :many
SELECT r.id AS run_id, r.state, r.issue_id, r.agent_id, r.created_at, r.started_at,
       r.defer_reason, r.last_error_code, r.head_sha, r.attempt,
       i.number AS issue_number, i.title AS issue_title,
       a.name AS agent_name,
       COALESCE(ru.in_tok, 0)::bigint AS in_tok,
       COALESCE(ru.out_tok, 0)::bigint AS out_tok,
       ru.cost_microusd, COALESCE(ru.unknown_cost, false) AS unknown_cost
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
LEFT JOIN agent a ON a.workspace_id = r.workspace_id AND a.id = r.agent_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = $1
  AND r.state IN ('queued','deferred','claimed','preparing','working','interrupted','cancelling','orphaned','review','blocked')
ORDER BY r.created_at DESC
LIMIT 200;

-- name: UsageByIssue :many
SELECT i.id, i.number, i.title,
       COALESCE(SUM(ru.in_tok), 0)::bigint AS in_tok,
       COALESCE(SUM(ru.out_tok), 0)::bigint AS out_tok,
       COALESCE(SUM(ru.cost_microusd), 0)::bigint AS cost_microusd,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown_cost
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
GROUP BY i.id, i.number, i.title
ORDER BY cost_microusd DESC, i.number DESC
LIMIT sqlc.arg('limit');

-- name: UsageByAgent :many
SELECT a.id, a.name,
       COALESCE(SUM(ru.in_tok), 0)::bigint AS in_tok,
       COALESCE(SUM(ru.out_tok), 0)::bigint AS out_tok,
       COALESCE(SUM(ru.cost_microusd), 0)::bigint AS cost_microusd,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown_cost
FROM run r
JOIN agent a ON a.workspace_id = r.workspace_id AND a.id = r.agent_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
GROUP BY a.id, a.name
ORDER BY cost_microusd DESC, a.name
LIMIT sqlc.arg('limit');

-- name: UsageByProject :many
SELECT p.id, p.name,
       COALESCE(SUM(ru.in_tok), 0)::bigint AS in_tok,
       COALESCE(SUM(ru.out_tok), 0)::bigint AS out_tok,
       COALESCE(SUM(ru.cost_microusd), 0)::bigint AS cost_microusd,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown_cost
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
JOIN project p ON p.workspace_id = i.workspace_id AND p.id = i.project_id AND p.deleted_at IS NULL
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
GROUP BY p.id, p.name
ORDER BY cost_microusd DESC, p.name
LIMIT sqlc.arg('limit');
