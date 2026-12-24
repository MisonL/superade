-- MISON-18（M5-C）：预算配置与软性告警台账。
-- 约定：
--   - 一律 workspace 限定（多租户纵深防御，同其余查询）；
--   - 预算写侧只走 Upsert（GET/PUT /budget 语义），PUT 即 upsert，不做并发版本判定；
--   - 消耗口径与成本归因一致：SUM(run_usage.cost_microusd)，cost 为 NULL 的
--     未知价用量不折算、不计入 spent（has_unknown 透出，页面标注）；
--   - soft:全表无任何读路径参与 run 门禁——超 limit 只进台账与通知，不拦 run。

-- name: UpsertWorkspaceBudget :one
INSERT INTO budget (id, workspace_id, scope, project_id, period, limit_microusd, warn_pct, enabled, created_by, updated_at)
VALUES (sqlc.arg('id'), sqlc.arg('workspace_id'), 'workspace', NULL, sqlc.arg('period'),
        sqlc.arg('limit_microusd'), sqlc.arg('warn_pct'), sqlc.arg('enabled'),
        sqlc.narg('created_by'), now())
ON CONFLICT (workspace_id, period) WHERE scope = 'workspace' DO UPDATE SET
  limit_microusd = EXCLUDED.limit_microusd,
  warn_pct = EXCLUDED.warn_pct,
  enabled = EXCLUDED.enabled,
  updated_at = now()
RETURNING *;

-- name: UpsertProjectBudget :one
INSERT INTO budget (id, workspace_id, scope, project_id, period, limit_microusd, warn_pct, enabled, created_by, updated_at)
VALUES (sqlc.arg('id'), sqlc.arg('workspace_id'), 'project', sqlc.arg('project_id'), sqlc.arg('period'),
        sqlc.arg('limit_microusd'), sqlc.arg('warn_pct'), sqlc.arg('enabled'),
        sqlc.narg('created_by'), now())
ON CONFLICT (workspace_id, project_id, period) WHERE scope = 'project' DO UPDATE SET
  limit_microusd = EXCLUDED.limit_microusd,
  warn_pct = EXCLUDED.warn_pct,
  enabled = EXCLUDED.enabled,
  updated_at = now()
RETURNING *;

-- name: GetBudget :one
SELECT * FROM budget WHERE workspace_id = $1 AND id = $2;

-- name: ListBudgetsForWorkspace :many
-- 告警评估用（daemon 上报路径）：取该空间全部启用预算，含项目级。预算是治理面，
-- 不因私有项目对上报路径收窄——收窄只发生在人的读取面（ListBudgetsVisible）。
SELECT * FROM budget
WHERE workspace_id = $1 AND enabled = true
ORDER BY scope, project_id NULLS FIRST, period;

-- name: ListBudgetsVisible :many
-- 读取面（GET /budget）：workspace 级全员可读；project 级沿用 MISON-29 的可见性谓词
-- ——私有项目的预算名/消耗对非成员不可见（admin_bypass 放行），并带出项目名供展示。
SELECT sqlc.embed(b), COALESCE(p.name, '')::text AS project_name
FROM budget b
LEFT JOIN project p ON p.workspace_id = b.workspace_id AND p.id = b.project_id
WHERE b.workspace_id = $1
  AND (b.scope = 'workspace'
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project pp
                      WHERE pp.workspace_id = b.workspace_id AND pp.id = b.project_id
                        AND pp.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = b.workspace_id AND pm.project_id = b.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
ORDER BY b.scope, b.project_id NULLS FIRST, b.period;

-- name: DeleteBudget :execresult
DELETE FROM budget WHERE workspace_id = $1 AND id = $2;

-- name: BudgetSpend :one
-- spent/has_unknown：since 为 NULL = 全量期（total）；传 UTC 月初 = 当期（monthly）。
-- project_id 为 NULL 只统计全空间；非空只统计该项目 issue 的 run。
-- 软删 issue 的用量照旧计入（花掉的钱是事实，口径与 UsageByAgent 一致）。
SELECT COALESCE(SUM(ru.cost_microusd), 0)::bigint AS spent,
       CAST(COALESCE(bool_or(ru.unknown_cost), false) AS BOOLEAN) AS has_unknown
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id
LEFT JOIN run_usage ru ON ru.run_id = r.id
WHERE r.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
  AND (sqlc.narg('project_id')::text IS NULL OR i.project_id = sqlc.narg('project_id'));

-- name: InsertBudgetAlert :execresult
-- 台账占位即去重：同 (budget, period, level) 只有第一次插入会影响 1 行，
-- 影响 0 行 = 本期该阈值已告警过，调用方据此不再发通知（恰好一次的落点）。
INSERT INTO budget_alert (id, workspace_id, budget_id, period_start, level, spent_microusd)
VALUES (sqlc.arg('id'), sqlc.arg('workspace_id'), sqlc.arg('budget_id'),
        sqlc.arg('period_start'), sqlc.arg('level'), sqlc.arg('spent_microusd'))
ON CONFLICT (budget_id, period_start, level) DO NOTHING;

-- name: ListBudgetAdminUserIDs :many
-- 告警受众 = workspace owner/admin（预算是治理配置，钱超了先拍板的人必须知道）。
-- 与收件箱受众口径一致，只发人（user），不发 agent。
SELECT m.user_id FROM membership m
WHERE m.workspace_id = $1 AND m.role IN ('owner','admin')
ORDER BY m.user_id;

-- name: ListBudgetAlertsForPeriods :many
-- GET /budget 用：回读本期已触发的告警级别，state 与"已经告过警"的事实一致
-- （spent 会随退款/重算变小，但已发过的告警不回收——展示以台账为准）。
SELECT * FROM budget_alert
WHERE workspace_id = $1;

-- name: GetRunIssueProject :one
-- 告警评估取 run 归属的项目（无项目归空串）：workspace 级预算不依赖它，
-- 项目级预算用它判定这次消耗该记到哪个项目预算头上。软删 issue 也解析（钱已花）。
SELECT COALESCE(i.project_id, '')::text AS project_id
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id
WHERE r.workspace_id = $1 AND r.id = $2;
