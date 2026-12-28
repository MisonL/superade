-- issue / comment / trigger_outcome / review_decision 的领域查询（MISON-8）。

-- name: NextIssueNumber :one
SELECT COALESCE(MAX(number), 0) + 1 FROM issue WHERE workspace_id = $1;

-- name: CreateIssue :one
INSERT INTO issue (
  id, workspace_id, number, title, description, status,
  assignee_type, assignee_id, project_id, priority,
  acceptance, ci_mode, source, originator_user_id
)
VALUES (
  $1, $2, $3, $4, $5, $6,
  sqlc.narg('assignee_type'), sqlc.narg('assignee_id'), sqlc.narg('project_id'), sqlc.narg('priority'),
  $7, $8, $9, sqlc.narg('originator_user_id')
)
RETURNING *;

-- name: GetIssue :one
SELECT * FROM issue
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: GetIssueByNumber :one
SELECT * FROM issue
WHERE workspace_id = $1 AND number = $2 AND deleted_at IS NULL;

-- name: ListIssues :many
-- 可见性收紧（MISON-14）：挂在私有项目下、调用者既非 project_member 又非
-- workspace owner/admin（admin_bypass）的 issue 不出现在列表里。
-- 搜索（MISON-27）：q 非空时按 search_text 的 trigram 子串匹配（ILIKE 模式在服务端
-- 转义过 %/_/\，这里不再二次加工）；相关度用 pg_trgm similarity 现算，排序键以
-- (number DESC, id) 收尾钉死，保证分页稳定。可见性过滤与 q 同时生效——搜索不是
-- 绕过 RBAC 的后门。
SELECT i.* FROM issue i
WHERE i.workspace_id = $1
  AND i.deleted_at IS NULL
  AND (sqlc.narg('project_id')::text IS NULL OR i.project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('status')::text IS NULL OR i.status = sqlc.narg('status'))
  AND (sqlc.narg('assignee_id')::text IS NULL OR i.assignee_id = sqlc.narg('assignee_id'))
  AND (sqlc.narg('q_pattern')::text IS NULL
       OR i.search_text ILIKE sqlc.narg('q_pattern')::text)
  AND (i.project_id IS NULL
       OR sqlc.narg('admin_bypass')::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = sqlc.narg('viewer_type')::text
                    AND pm.member_id = sqlc.narg('viewer_id')::text))
ORDER BY CASE WHEN sqlc.narg('q')::text IS NULL THEN 0
              ELSE -similarity(i.search_text, sqlc.narg('q')::text) END,
         i.number DESC, i.id
LIMIT $2 OFFSET $3;

-- name: UpdateIssue :one
UPDATE issue
SET title       = COALESCE(sqlc.narg('title'), title),
    description = COALESCE(sqlc.narg('description'), description),
    acceptance  = COALESCE(sqlc.narg('acceptance'), acceptance),
    priority    = COALESCE(sqlc.narg('priority'), priority),
    project_id  = COALESCE(sqlc.narg('project_id'), project_id),
    ci_mode     = COALESCE(sqlc.narg('ci_mode'), ci_mode),
    updated_at  = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: UpdateIssueStatus :one
UPDATE issue
SET status = $3, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: UpdateIssueAssignee :one
UPDATE issue
SET assignee_type = sqlc.narg('assignee_type'),
    assignee_id   = sqlc.narg('assignee_id'),
    updated_at    = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: IssueRequestReview :one
UPDATE issue
SET review_requested_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteIssue :one
UPDATE issue
SET deleted_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: CreateComment :one
INSERT INTO comment (
  id, workspace_id, issue_id, parent_id, author_type, author_id,
  content, source, intent, mentions, steer_run_id
)
VALUES (
  $1, $2, $3, sqlc.narg('parent_id'), $4, $5,
  $6, $7, sqlc.narg('intent'), $8, sqlc.narg('steer_run_id')
)
RETURNING *;

-- name: GetComment :one
SELECT * FROM comment
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: ListCommentsByIssue :many
-- 搜索（MISON-27）：q_pattern 同 ListIssues 的服务端转义口径。不匹配时保持
-- created_at 线程序；匹配时相关度优先、以 (created_at, id) 收尾保分页稳定。
SELECT * FROM comment
WHERE workspace_id = $1 AND issue_id = $2 AND deleted_at IS NULL
  AND (sqlc.narg('q_pattern')::text IS NULL OR search_text ILIKE sqlc.narg('q_pattern')::text)
ORDER BY CASE WHEN sqlc.narg('q')::text IS NULL THEN 0
              ELSE -similarity(search_text, sqlc.narg('q')::text) END,
         created_at, id
LIMIT $3 OFFSET $4;

-- name: UpdateCommentContent :one
UPDATE comment
SET content = $3
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteComment :one
UPDATE comment
SET deleted_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: CreateTriggerOutcome :one
INSERT INTO trigger_outcome (id, workspace_id, comment_id, intent, target_kind, target_id, outcome, reason_code)
VALUES ($1, $2, $3, $4, $5, $6, $7, sqlc.narg('reason_code'))
RETURNING *;

-- name: ListTriggerOutcomesByComment :many
SELECT * FROM trigger_outcome
WHERE workspace_id = $1 AND comment_id = $2
ORDER BY created_at;

-- name: ListTriggerOutcomesByTarget :many
SELECT * FROM trigger_outcome
WHERE workspace_id = $1 AND target_kind = $2 AND target_id = $3
ORDER BY created_at;

-- name: CreateReviewDecision :one
-- decided_at 与 attempt 由写侧显式落（MISON-49）：decided_at 走服务时钟 s.now()，
-- 与 run.review_requested_at 同钟源，指标与回放不再拿库侧 now() 跨钟比较；
-- attempt 记"被评审的那一轮"（reject 自增前、approve 现值），回放归属不再推断。
INSERT INTO review_decision (id, workspace_id, run_id, reviewer_id, decision, reason, head_sha, ci_ref, decided_at, attempt)
VALUES ($1, $2, $3, $4, $5, $6, $7, sqlc.narg('ci_ref'), $8, $9)
RETURNING *;

-- name: ListReviewDecisionsByRun :many
SELECT * FROM review_decision
WHERE workspace_id = $1 AND run_id = $2
ORDER BY decided_at;

-- name: CreateIssueStatus :exec
-- 幂等铺默认状态集：workspace 可能由 M4-C 的 identity 建（它不知道 issue_status 目录），
-- 也可能由领域侧建，所以 seeding 必须能重复执行且并发安全。
INSERT INTO issue_status (id, workspace_id, key, name, category)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, key) DO NOTHING;

-- name: GetIssueStatus :one
SELECT * FROM issue_status
WHERE workspace_id = $1 AND key = $2;

-- name: ListIssueStatuses :many
SELECT * FROM issue_status
WHERE workspace_id = $1
ORDER BY id;

-- name: CountSteerOutcomes :one
-- steer 额度：每 run 每来源<=5、全 agent<=20（SPEC-P1-03 §7）。authorType 传 NULL 表示统计全部来源。
SELECT count(*) FROM trigger_outcome t
JOIN comment c ON c.id = t.comment_id
WHERE t.workspace_id = $1 AND t.target_kind = 'run' AND t.target_id = $2
  AND t.outcome = 'steered'
  AND (sqlc.narg('author_type')::text IS NULL OR c.author_type = sqlc.narg('author_type'));

-- name: ListRunsByIssueForUpdate :many
SELECT * FROM run
WHERE workspace_id = $1 AND issue_id = $2
  AND state NOT IN ('merged','cancelled','coalesced')
  AND NOT (state = 'failed' AND attempt >= max_attempts)
ORDER BY created_at
FOR UPDATE;
