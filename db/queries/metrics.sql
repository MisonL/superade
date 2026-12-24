-- MISON-19（M5-F）· SPEC-P1-01 §6 度量的取数层：`GET /api/v1/metrics/summary` 专用。
-- 全部只读聚合，一律 workspace 过滤，并沿用 MISON-14/29 的私有项目可见性谓词
-- （非成员经指标看不到私有项目的任何计数、时长与金额——指标不是 RBAC 后门）。
-- 逐条指标口径（lead time / 一次通过率 / 返工率 / 评审等待 / 每项目成本）在
-- internal/service/metrics.go 与对应查询注释里成文；端点返回值与手工 SQL 核对
-- 见 internal/handler/mison19_m2exit_pg_test.go。

-- name: MetricsDeliveredRunFacts :many
-- 「已交付 run」事实行：received ≥1 approve 决策的 run 每行一条。服务层据此算
-- 前三项指标（口径在 Go 侧注释，这里钉数据源）：
--   delivered_at     = 该 run 最新一条 approve 的 decided_at（window 按其过滤）；
--   issue_created    = issue.created_at（lead time 起点，SPEC §6 原文口径）；
--   review_requested = run.review_requested_at。该列在每次进 review 时重写
--                      （service/run.go applyRunTransition 与 RequestIssueReview 同刻），
--                      因此与「最新 approve」配对的是最后一段等待——返工前的旧段
--                      时间戳已被覆盖，不参与评审等待统计（宁缺毋假）。
--   reworked         = 该 run 是否收到过 reject 决策。reject→queued 会把 attempt+1，
--                      这就是 §6「返工率（reject→attempt>1）」的落库形态；用决策
--                      存在性而非 attempt>1 判定，避免 failed 重试边同样加 attempt
--                      造成的误计（失败重试不是评审返工）。
-- 软删 issue 不入账（与 ListIssues/dashboard 同口径）。
SELECT r.id AS run_id,
       i.id AS issue_id,
       COALESCE(i.project_id, '') AS project_id,
       COALESCE(p.name, '') AS project_name,
       i.created_at AS issue_created,
       (SELECT max(rd.decided_at)::timestamptz FROM review_decision rd
         WHERE rd.workspace_id = r.workspace_id AND rd.run_id = r.id
           AND rd.decision = 'approve') AS delivered_at,
       r.review_requested_at,
       EXISTS (SELECT 1 FROM review_decision rd2
         WHERE rd2.workspace_id = r.workspace_id AND rd2.run_id = r.id
           AND rd2.decision = 'reject') AS reworked
FROM run r
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
LEFT JOIN project p ON p.workspace_id = i.workspace_id AND p.id = i.project_id AND p.deleted_at IS NULL
WHERE r.workspace_id = $1
  AND EXISTS (SELECT 1 FROM review_decision rd3
    WHERE rd3.workspace_id = r.workspace_id AND rd3.run_id = r.id
      AND rd3.decision = 'approve'
      AND (sqlc.narg('since')::timestamptz IS NULL OR rd3.decided_at >= sqlc.narg('since')))
  AND (sqlc.narg('project_id')::text IS NULL OR i.project_id = sqlc.narg('project_id'))
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project pv
                      WHERE pv.workspace_id = i.workspace_id AND pv.id = i.project_id
                        AND pv.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
ORDER BY delivered_at DESC
LIMIT 1000;

-- name: MetricsRejectDecisionCount :one
-- 窗口内评审打回决策数（返工率参考项：分母之外的绝对量，供「返工发生在哪」定位）。
SELECT count(*)::bigint AS rejections
FROM review_decision rd
JOIN run r ON r.workspace_id = rd.workspace_id AND r.id = rd.run_id
JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
WHERE rd.workspace_id = $1 AND rd.decision = 'reject'
  AND (sqlc.narg('since')::timestamptz IS NULL OR rd.decided_at >= sqlc.narg('since'))
  AND (sqlc.narg('project_id')::text IS NULL OR i.project_id = sqlc.narg('project_id'))
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project pv
                      WHERE pv.workspace_id = i.workspace_id AND pv.id = i.project_id
                        AND pv.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text));

-- name: MetricsProjectCost :many
-- 每项目成本（SPEC §6「run_usage×model_price 聚合 project」）。金额口径取
-- MISON-23 的核验权威值（0009 注释钉死 + MISON-26 final 收紧，与看板小计一致）：
--   无终态核验行（含运行中的预览核验）→ 用上报值 run_usage.cost_microusd；
--   final 核验 status='unknown_cost' → 不计金额、进 unknown_runs（未知价不按 0 入账）；
--   final 核验可核 → COALESCE(recost_microusd, cost_microusd)（recost 即价目重算值）。
-- window 按 run.created_at 过滤（与 /usage 聚合同口径）；未挂项目的 run 归
-- project_id='' 桶，前端展示为「未归项目」。
WITH run_cost AS (
  SELECT COALESCE(i.project_id, '') AS project_id,
         COALESCE(p.name, '') AS project_name,
         CASE
           WHEN rcc.final IS NOT TRUE THEN
             CASE WHEN ru.unknown_cost THEN NULL ELSE ru.cost_microusd END
           WHEN rcc.status = 'unknown_cost' THEN NULL
           ELSE COALESCE(rcc.recost_microusd, ru.cost_microusd)
         END AS cost,
         CASE
           WHEN rcc.final IS NOT TRUE THEN COALESCE(ru.unknown_cost, false)
           WHEN rcc.status = 'unknown_cost' THEN true
           ELSE false
         END AS unknown
  FROM run r
  JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
  LEFT JOIN project p ON p.workspace_id = i.workspace_id AND p.id = i.project_id AND p.deleted_at IS NULL
  LEFT JOIN run_usage ru ON ru.run_id = r.id
  LEFT JOIN run_cost_check rcc ON rcc.run_id = r.id
  WHERE r.workspace_id = $1
    AND (sqlc.narg('since')::timestamptz IS NULL OR r.created_at >= sqlc.narg('since'))
    AND (sqlc.narg('project_id')::text IS NULL OR i.project_id = sqlc.narg('project_id'))
    AND (i.project_id IS NULL
         OR sqlc.narg('admin_bypass')::bool IS TRUE
         OR NOT EXISTS (SELECT 1 FROM project pv
                        WHERE pv.workspace_id = i.workspace_id AND pv.id = i.project_id
                          AND pv.visibility = 'private')
         OR EXISTS (SELECT 1 FROM project_member pm
                    WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                      AND pm.member_type = sqlc.narg('viewer_type')::text
                      AND pm.member_id = sqlc.narg('viewer_id')::text))
)
SELECT project_id,
       COALESCE(MAX(project_name), '')::text AS project_name,
       COALESCE(SUM(cost), 0)::bigint AS cost_microusd,
       COUNT(*)::bigint AS runs,
       COUNT(*) FILTER (WHERE unknown)::bigint AS unknown_runs
FROM run_cost
GROUP BY project_id
ORDER BY cost_microusd DESC, project_id;
