-- MISON-33（M3-D）：Skills 最简集——skill 内容 CRUD + agent 整组绑定 + run 注入读取。
-- 全部查询带 workspace_id（跨租户边界在服务层 requireScope 之后仍由 SQL 兜底）。

-- name: CreateSkill :one
INSERT INTO skill (id, workspace_id, name, description, content, visibility, created_by_type, created_by)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg('created_by_type'), sqlc.narg('created_by'))
RETURNING *;

-- name: GetSkill :one
SELECT * FROM skill
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: ListSkills :many
SELECT id, workspace_id, name, description, visibility, revision,
       created_by_type, created_by, created_at, updated_at
FROM skill
WHERE workspace_id = $1 AND deleted_at IS NULL
ORDER BY name
LIMIT 200;

-- name: PatchSkill :one
-- PATCH 语义：NULL = 不改该列（空串是合法的"清空"取值，用 narg 区分两者）。
-- 每次实际改动 revision +1：run 注入记录所用 revision，绑定/内容变更可追溯。
UPDATE skill SET
  description = COALESCE(sqlc.narg('description'), description),
  content     = COALESCE(sqlc.narg('content'), content),
  visibility  = COALESCE(sqlc.narg('visibility'), visibility),
  revision    = revision + 1,
  updated_at  = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: DeleteSkill :one
UPDATE skill SET deleted_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: ListAgentSkills :many
-- run 注入用：按绑定取技能正文，名字序保证注入顺序稳定（同一绑定集两次组装结果
-- 逐字节一致，契约测试按这条钉）。软删技能不出现在注入里。private 正文是否允许进
-- run 不由这里判断——绑定动作已在服务层收紧（非 admin 只能绑自己的 private），
-- 绑上即代表创建者/管理员同意随该 agent 的 run 注入。
SELECT s.id, s.name, s.revision, s.visibility, s.content
FROM agent_skill_binding b
JOIN skill s ON s.workspace_id = b.workspace_id AND s.id = b.skill_id
WHERE b.workspace_id = $1 AND b.agent_id = $2 AND s.deleted_at IS NULL
ORDER BY s.name;

-- name: ListAgentSkillBindings :many
-- 绑定视图（GET /agents/{id}/skills）：只回名字与 revision，不外泄正文。
SELECT s.id, s.name, s.revision
FROM agent_skill_binding b
JOIN skill s ON s.workspace_id = b.workspace_id AND s.id = b.skill_id
WHERE b.workspace_id = $1 AND b.agent_id = $2 AND s.deleted_at IS NULL
ORDER BY s.name;

-- name: CountSkillsByID :many
-- 整组替换前的存在性校验：只数未软删的行，缺号即显式 400（不静默丢绑定）。
SELECT id FROM skill
WHERE workspace_id = $1 AND id = ANY($2::text[]) AND deleted_at IS NULL;

-- name: DeleteAgentSkills :exec
-- 整组替换第一步（调用方在同一事务里，失败一起回滚）。
DELETE FROM agent_skill_binding WHERE workspace_id = $1 AND agent_id = $2;

-- name: InsertAgentSkillBindings :exec
-- 整组替换第二步：空数组即"只删不增"（全解绑）。
INSERT INTO agent_skill_binding (workspace_id, agent_id, skill_id)
SELECT $1, $2, unnest(sqlc.arg('skill_ids')::text[]);

-- name: CountSkillBindings :one
-- 已绑定技能的正文是各绑定 agent 每次 run 的提示词输入（MISON-46）：PATCH 前数一遍
-- 是否有人读它，决定是否走"仅真人创建者/管理员可改"的收紧。
SELECT count(*) FROM agent_skill_binding
WHERE workspace_id = $1 AND skill_id = $2;
