-- MISON-23（M5-H）：模型供应商、价目与成本核验结果（SPEC-P1-01 §4 Must#4、§5「成本」）。
-- 全部按 workspace_id 强制过滤（多租户纵深防御）；价目只增不改不删：
-- 改价 = 新增 version + effective_from，历史价行永远可复算（无 UPDATE/DELETE 出口）。

-- ------------------------------------------------------------ model_provider

-- name: CreateModelProvider :one
INSERT INTO model_provider (id, workspace_id, name, kind, base_url, secret_id, enabled)
VALUES ($1, $2, $3, $4, $5, sqlc.narg('secret_id'), $6)
RETURNING *;

-- name: GetModelProvider :one
SELECT * FROM model_provider WHERE workspace_id = $1 AND id = $2;

-- name: ListModelProviders :many
SELECT * FROM model_provider WHERE workspace_id = $1 ORDER BY name;

-- name: UpdateModelProvider :one
-- narg = 传 NULL 表示该列不动（enabled 用指针区分"未提供"与显式 false）。
UPDATE model_provider
SET name       = COALESCE(sqlc.narg('name'), name),
    base_url   = COALESCE(sqlc.narg('base_url'), base_url),
    secret_id  = COALESCE(sqlc.narg('secret_id'), secret_id),
    enabled    = COALESCE(sqlc.narg('enabled'), enabled)
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: DeleteModelProvider :exec
DELETE FROM model_provider WHERE workspace_id = $1 AND id = $2;

-- ------------------------------------------------------------ model_price

-- name: NextModelPriceVersion :one
-- 改价语义的服务端实现：新版本号 = 该模型现有最大版本 + 1，客户端不能自选。
SELECT COALESCE(MAX(version), 0)::int FROM model_price WHERE workspace_id = $1 AND model = $2;

-- name: CreateModelPrice :one
INSERT INTO model_price (id, workspace_id, model, version, price_in, price_out, price_cache_read, currency, effective_from)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg('price_cache_read'), $7, $8)
RETURNING *;

-- name: GetModelPrice :one
SELECT * FROM model_price WHERE workspace_id = $1 AND id = $2;

-- name: ListModelPrices :many
-- model 未提供（NULL）时列全部；提供则按模型过滤（含历史版本）。
SELECT * FROM model_price
WHERE workspace_id = $1
  AND (sqlc.narg('model')::text IS NULL OR model = sqlc.narg('model')::text)
ORDER BY model, effective_from DESC, version DESC
LIMIT $2;

-- name: EffectiveModelPrice :one
-- 取价锚点 = run 完成时刻；同刻多版按版本号大者生效（改价事务里时间可能相同）。
SELECT * FROM model_price
WHERE workspace_id = $1 AND model = $2 AND effective_from <= $3
ORDER BY effective_from DESC, version DESC
LIMIT 1;

-- ------------------------------------------------------------ run_cost_check

-- name: UpsertRunCostCheck :one
-- 每 run 一行：recheck 原地覆盖（checked_at 恒为本次）。锚点保留规则在服务层
-- （final + 用量指纹一致才沿用旧 completion_ts），这里只忠实落传入值。
INSERT INTO run_cost_check (
  run_id, workspace_id, status, reason_code, model, provider_id,
  price_id, price_version, completion_ts, final, usage_in, usage_out, usage_cache,
  reported_microusd, recost_microusd, delta_microusd, checked_at)
VALUES ($1, $2, $3, $4, sqlc.narg('model'), sqlc.narg('provider_id'),
        sqlc.narg('price_id'), sqlc.narg('price_version'), $5, $6,
        sqlc.narg('usage_in'), sqlc.narg('usage_out'), sqlc.narg('usage_cache'),
        sqlc.narg('reported_microusd'), sqlc.narg('recost_microusd'), sqlc.narg('delta_microusd'), now())
ON CONFLICT (run_id) DO UPDATE SET
  status            = EXCLUDED.status,
  reason_code       = EXCLUDED.reason_code,
  model             = EXCLUDED.model,
  provider_id       = EXCLUDED.provider_id,
  price_id          = EXCLUDED.price_id,
  price_version     = EXCLUDED.price_version,
  completion_ts     = EXCLUDED.completion_ts,
  final             = EXCLUDED.final,
  usage_in          = EXCLUDED.usage_in,
  usage_out         = EXCLUDED.usage_out,
  usage_cache       = EXCLUDED.usage_cache,
  reported_microusd = EXCLUDED.reported_microusd,
  recost_microusd   = EXCLUDED.recost_microusd,
  delta_microusd    = EXCLUDED.delta_microusd,
  checked_at        = now()
RETURNING *;

-- name: GetRunCostCheck :one
SELECT * FROM run_cost_check WHERE workspace_id = $1 AND run_id = $2;

-- ------------------------------------------------------------ 配套小查询

-- name: SetRunUsageUnknownCost :exec
-- 缺价/币种异常等"给不出可核验成本"的情形显式钉住 unknown_cost（不得按 0 计入聚合）。
UPDATE run_usage SET unknown_cost = true WHERE run_id = $1;

-- name: SetRunUsageCostKnown :exec
-- 终态核验成功（一致或已按价目重算出权威值）后清除 unknown 标记；
-- cost_microusd 本身不动（它只存 daemon 上报值，服务端权威成本在 run_cost_check.recost）。
UPDATE run_usage SET unknown_cost = false WHERE run_id = $1;

-- name: UpdateSecretCiphertext :exec
-- BYO API key 轮换：原地覆盖同一 secret 行的密文与 key 引用；明文只在参数里过境，
-- 任何读出口都不返回它。created_at 不动（行身份连续）。
UPDATE secret SET ciphertext = $2, key_id = $3 WHERE id = $1;

-- name: DeleteSecretByID :exec
-- 删除供应商时回收其 model 域密钥（服务层先按 name/scope/workspace 三重匹配再调）。
DELETE FROM secret WHERE workspace_id = $1 AND id = $2 AND scope = 'model';
