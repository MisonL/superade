-- 私有项目 RBAC（MISON-14）：project_member / project_repo 的读写与可见性判定。
-- 约定（SPEC-P1-02 §1/§3、ADR-014 §2）：
--   - private 项目仅 project_member（member_type/member_id 匹配调用者）可读；
--   - workspace owner/admin 是治理例外，服务层回填 admin_bypass 后不再受限；
--   - repo 绑定是 (project_id, repo_id) 主键：绑定/解绑天然幂等。

-- name: GetProjectAnyState :one
-- 可见性判定专用：软删的私有项目仍对其 issue/run 保持 private 约束，
-- 避免"删项目"把历史数据反向暴露给非成员。
SELECT * FROM project
WHERE workspace_id = $1 AND id = $2;

-- name: UpsertProjectMember :one
INSERT INTO project_member (id, workspace_id, project_id, member_type, member_id, role)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (project_id, member_type, member_id)
DO UPDATE SET role = EXCLUDED.role
RETURNING *;

-- name: ListProjectMembers :many
SELECT * FROM project_member
WHERE workspace_id = $1 AND project_id = $2
ORDER BY member_type, member_id;

-- name: GetProjectMember :one
SELECT * FROM project_member
WHERE workspace_id = $1 AND project_id = $2 AND member_type = $3 AND member_id = $4;

-- name: DeleteProjectMember :exec
DELETE FROM project_member
WHERE workspace_id = $1 AND project_id = $2 AND member_type = $3 AND member_id = $4;

-- name: ExistsProjectMember :one
SELECT EXISTS (
  SELECT 1 FROM project_member
  WHERE workspace_id = $1 AND project_id = $2 AND member_type = $3 AND member_id = $4
) AS exists;

-- name: BindProjectRepo :one
INSERT INTO project_repo (project_id, repo_id, workspace_id)
VALUES ($1, $2, $3)
ON CONFLICT (project_id, repo_id) DO NOTHING
RETURNING *;

-- name: GetProjectRepo :one
SELECT * FROM project_repo
WHERE workspace_id = $1 AND project_id = $2 AND repo_id = $3;

-- name: ListProjectRepos :many
SELECT r.* FROM project_repo pr
JOIN repo r ON r.workspace_id = pr.workspace_id AND r.id = pr.repo_id
WHERE pr.workspace_id = $1 AND pr.project_id = $2
ORDER BY r.created_at, r.id;

-- name: UnbindProjectRepo :exec
DELETE FROM project_repo
WHERE workspace_id = $1 AND project_id = $2 AND repo_id = $3;

-- name: ExistsProjectRepo :one
SELECT EXISTS (
  SELECT 1 FROM project_repo
  WHERE workspace_id = $1 AND project_id = $2 AND repo_id = $3
) AS exists;

-- name: CountProjectRepos :one
SELECT count(*) FROM project_repo
WHERE workspace_id = $1 AND project_id = $2;
