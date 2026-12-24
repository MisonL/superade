-- 看板三视图与成本归因（MISON-12 / SPEC-P1-01 §4-11）：只读聚合，一律 workspace 过滤。
-- 看板最小集 = 在跑（含排队/挂起）、待评审、阻塞，按人·agent 归组；成本来自 run_usage。
-- MISON-29（SPEC-P1-01 §4-1）：私有项目的 issue/run 计数与项目名不得经看板/成本页
-- 泄露给非成员——四个查询统一挂与 ListIssues 相同的可见性谓词：admin_bypass
-- （workspace owner/admin，服务层回填）放行全部；issue 未挂项目、项目未解析
-- （悬挂引用）或非私有放行；私有项目要求 project_member 命中调用者。软删的
-- 私有项目保持私有约束（与 guardIssue 链同口径）。

-- name: ListDashboardRuns :many
-- MISON-26（M5-I）扩列（只加不改，既有列语义原样）：
--   归因到人需要的 issue 人际列（assignee_type/assignee_id/originator_user_id + 姓名），
--   MISON-23 核验结果原样带回（run_cost_check.status / recost / final——权威成本与
--   unknown_cost 翻转在服务层按 0009 注释口径计算：仅 final=true 的核验可翻转标记与
--   成本，unknown_cost 行不计金额、权威值 = COALESCE(recost, 上报值)），
--   以及 inquire 在等人答复的行级信号（issue_context.open_questions 存在
--   status='open' 且 run_id 命中的条目——inquire 边此前只写 outcome/context，run 行
--   自身不留痕，服务层同时把 last_error_code 补写为 inquire_awaiting_human，
--   本信号只兜住存量旧行）。可见性谓词不动：私有项目行整体不可见，扩列不放大范围。
SELECT r.id AS run_id, r.state, r.issue_id, r.agent_id, r.created_at, r.started_at,
       r.defer_reason, r.last_error_code, r.head_sha, r.attempt,
       r.evidence_verified_by,
       i.number AS issue_number, i.title AS issue_title,
       i.assignee_type, i.assignee_id, i.originator_user_id,
       a.name AS agent_name,
       ou.name AS originator_name, au.name AS assignee_name,
       COALESCE(ru.in_tok, 0)::bigint AS in_tok,
       COALESCE(ru.out_tok, 0)::bigint AS out_tok,
       ru.cost_microusd, COALESCE(ru.unknown_cost, false) AS unknown_cost,
       rcc.status AS cost_check_status, rcc.recost_microusd, rcc.final AS cost_check_final,
       EXISTS (
         SELECT 1 FROM issue_context ic
         WHERE ic.issue_id = r.issue_id
           AND jsonb_typeof(ic.state->'open_questions') = 'array'
           AND EXISTS (
             SELECT 1 FROM jsonb_array_elements(ic.state->'open_questions') q
             WHERE q->>'status' = 'open' AND q->>'run_id' = r.id
           )
       ) AS await_answer
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
LEFT JOIN agent a ON a.workspace_id = r.workspace_id AND a.id = r.agent_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
LEFT JOIN run_cost_check rcc ON rcc.run_id = r.id
LEFT JOIN users ou ON ou.id = NULLIF(i.originator_user_id, '')
LEFT JOIN users au ON au.id = CASE WHEN i.assignee_type = 'user' THEN NULLIF(i.assignee_id, '') END
WHERE r.workspace_id = $1
  AND r.state IN ('queued','deferred','claimed','preparing','working','interrupted','cancelling','orphaned','review','blocked')
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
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
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
GROUP BY i.id, i.number, i.title
ORDER BY cost_microusd DESC, i.number DESC
LIMIT sqlc.arg('limit');

-- name: UsageByAgent :many
-- issue 联表不带 deleted_at 过滤：软删 issue 的历史用量仍计入 agent 归因
-- （MISON-12 现状），但其私有项目归属对非成员不可见（谓词照常收紧）。
SELECT a.id, a.name,
       COALESCE(SUM(ru.in_tok), 0)::bigint AS in_tok,
       COALESCE(SUM(ru.out_tok), 0)::bigint AS out_tok,
       COALESCE(SUM(ru.cost_microusd), 0)::bigint AS cost_microusd,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown_cost
FROM run r
JOIN agent a ON a.workspace_id = r.workspace_id AND a.id = r.agent_id
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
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
  AND (p.visibility <> 'private'
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = p.workspace_id AND pm.project_id = p.id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
GROUP BY p.id, p.name
ORDER BY cost_microusd DESC, p.name
LIMIT sqlc.arg('limit');

-- name: UsageByOwner :many
-- MISON-18（M5-C）按人归因：人 = issue 创建人 originator_user_id（须真实存在——
-- agent 建单时该列存的是 agent id，join 不上 users 就退到真人指派人），
-- 再无则归"未归因"桶（owner_id 空串）。未知价用量只标记不折算，cost NULL 不进 SUM。
-- 可见性收紧沿用 MISON-29 谓词：私有项目的成本对非成员不可见（admin 例外）。
SELECT CAST(CASE
         WHEN ou.id IS NOT NULL THEN i.originator_user_id
         WHEN i.assignee_type = 'user' AND au.id IS NOT NULL THEN i.assignee_id
         ELSE ''
       END AS text) AS owner_id,
       COALESCE(ou.name, au.name, '') AS owner_name,
       COALESCE(SUM(ru.in_tok), 0)::bigint AS in_tok,
       COALESCE(SUM(ru.out_tok), 0)::bigint AS out_tok,
       COALESCE(SUM(ru.cost_microusd), 0)::bigint AS cost_microusd,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown_cost
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
LEFT JOIN users ou ON ou.id = NULLIF(i.originator_user_id, '')
LEFT JOIN users au ON au.id = CASE WHEN i.assignee_type = 'user' THEN NULLIF(i.assignee_id, '') END
WHERE r.workspace_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
GROUP BY 1, 2
ORDER BY cost_microusd DESC, owner_id
LIMIT sqlc.arg('limit');
