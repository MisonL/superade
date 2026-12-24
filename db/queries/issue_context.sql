-- issue_context 结构化状态（MISON-22 / M5-G）：当前态读写与乐观并发。
-- 约定（SPEC-P1-03 §1、SPEC-P1-01 §5）：
--   - 一个 issue 一行，revision 单调递增；PATCH 带 expected_revision，不匹配即 409；
--   - 所有查询都带 workspace_id，不依赖调用方传对参数（跨空间按不存在处理）；
--   - 写入统一走服务层：与事件脊柱同事务，因此这里只提供 CAS，不提供裸 UPDATE。

-- name: GetIssueContext :one
SELECT * FROM issue_context
WHERE workspace_id = $1 AND issue_id = $2;

-- name: GetIssueContextForUpdate :one
SELECT * FROM issue_context
WHERE workspace_id = $1 AND issue_id = $2
FOR UPDATE;

-- name: CreateIssueContext :one
INSERT INTO issue_context (issue_id, workspace_id, state, revision, updated_by_type, updated_by)
VALUES ($1, $2, $3, 1, $4, $5)
ON CONFLICT (issue_id) DO NOTHING
RETURNING *;

-- name: UpdateIssueContextCAS :one
-- revision = $4 不成立即 0 行：调用方据此回 409 revision_conflict（并发写不静默覆盖）。
UPDATE issue_context
SET state = $3,
    revision = revision + 1,
    updated_at = now(),
    updated_by_type = $5,
    updated_by = $6
WHERE workspace_id = $1 AND issue_id = $2 AND revision = $4
RETURNING *;
