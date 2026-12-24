-- MISON-23（M5-H）· SPEC-P1-01 §4 Must#4 / §5「成本」：模型供应商与价目的服务层接入
-- 所需的核验数据落库。model_provider / model_price 表在 0001 已建但零引用，
-- 本迁移不改它们的结构，只补「核验」这一层：CRUD 直接复用 0001 列。
--
-- 口径（写在这里，服务层与测试都按这段执行）：
--   - price_in / price_out / price_cache_read 单位 = 微美元 / 每 100 万 token
--     （与 run_usage.cost_microusd 同量纲；price_in=3000000 即 $3/MTok）。
--   - 重算值 = Σ floor(tok × price / 1_000_000)，逐项取整再求和（不是求和后再除），
--     与常见账单口径一致，且结果只依赖落库的整数，可复算。
--   - cache_read_tok：daemon 的 run.usage 早就上报 cache_read，但一直没落库，
--     核验要按 price_cache_read 重算就必须有这一列。它是重算的数据源列。
--   - run_usage.cost_microusd 语义保持纯粹：只存 daemon 上报值（NULL = 没报过）。
--     服务端权威成本 = run_cost_check.recost_microusd；MISON-18 的 usage 聚合与
--     MISON-19 的每项目成本按 run_id JOIN 附表取 status / recost / delta——
--     每 run 的对账成本取 COALESCE(recost_microusd, cost_microusd)，
--     status='unknown_cost' 的行不得按 0 计入。本 issue 不动 dashboard.go。
--   - completion_ts 是取价锚点：核验按「run 完成时刻生效」的价目重算；
--     改价只新增 version + effective_from，历史 run 的核验结果因此不变
--     （final + 用量指纹锁定锚点，返工重新完成才会移动锚点，见服务层规则）。
--   - unknown_cost 标记只在终态核验翻转：可核验（verified/mismatch）→ false，
--     无价可核 → true；运行中的预览核验不改标记（成本此时仍非终值）。
-- 编号按 MISON-5 分工表预留（0009 = MISON-23；0007 归 MISON-18），不顺延。

-- run_usage 补重算需要的两个数据列（provider 归因 + 缓存读 token）。
ALTER TABLE run_usage ADD COLUMN cache_read_tok BIGINT NOT NULL DEFAULT 0;
ALTER TABLE run_usage ADD COLUMN provider_id TEXT;

CREATE TABLE run_cost_check (
  run_id             TEXT PRIMARY KEY REFERENCES run(id) ON DELETE CASCADE,
  workspace_id       TEXT NOT NULL REFERENCES workspace(id),
  -- cost_verified = 上报值与重算值一致，或无上报且完成态按价目重算成立；
  -- cost_mismatch = 上报值与重算值不符（delta_microusd 记偏差量，正数=上报偏高）；
  -- unknown_cost  = 完成时刻无生效价 / 币种不支持 / 有缓存用量但无缓存单价 / 无用可核。
  status             TEXT NOT NULL CHECK (status IN ('cost_verified','cost_mismatch','unknown_cost')),
  reason_code        TEXT NOT NULL,
  model              TEXT,
  provider_id        TEXT,
  price_id           TEXT,
  price_version      INTEGER,
  completion_ts      TIMESTAMPTZ NOT NULL,
  -- final = 本次核验发生在 run 的完成态（review/failed/cancelled/merged）；
  -- 配套记录核验时的用量指纹，recheck 只在"同一轮完成、同一份用量"上锁锚点，
  -- 返工产生新用量后按新的完成时刻重锚，历史核验结果不被后续改价追溯篡改。
  final              BOOLEAN NOT NULL DEFAULT false,
  usage_in           BIGINT,
  usage_out          BIGINT,
  usage_cache        BIGINT,
  reported_microusd  BIGINT,
  recost_microusd    BIGINT,
  delta_microusd     BIGINT,
  checked_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- MISON-18 聚合与治理扫描按空间+状态取行；单 run 读走主键。
CREATE INDEX idx_run_cost_check_ws_status ON run_cost_check (workspace_id, status);
-- 核验时间线（"最近核验过哪些"）是运维巡检口径。
CREATE INDEX idx_run_cost_check_checked ON run_cost_check (workspace_id, checked_at DESC);
