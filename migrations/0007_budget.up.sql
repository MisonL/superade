-- MISON-18（M5-C）：软性预算告警（SPEC-P1-03 §1 GET/PUT /budget、SPEC-P1-01 §6 度量）。
-- 口径钉死三件事：
--   1) 软性——本表只驱动告警，超限不拦 run（没有任何读写路径以预算为门禁）；
--   2) 预算按 period 滚动，P1 支持 monthly（自然月，UTC）与 total（全量，不再滚动）；
--   3) budget_alert 是告警台账：(budget_id, period_start, level) 唯一——同一预算同一期
--      同一阈值恰好告警一次，用量重放/继续增长都不会再发（幂等去重的落点）。
-- 金额列与 run_usage.cost_microusd 同单位（微美元）。上限加 CHECK 是为了让
-- limit*warn_pct/100 在 int64 内永不溢出：9e15 微美元 = $9e9，远超真实预算量级，
-- 而 spent 侧阈值比较不需要乘法（over 直接比 spent>=limit，见 service 注释）。

CREATE TABLE budget (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  scope           TEXT NOT NULL CHECK (scope IN ('workspace','project')),
  project_id      TEXT,
  period          TEXT NOT NULL DEFAULT 'monthly' CHECK (period IN ('monthly','total')),
  limit_microusd  BIGINT NOT NULL CHECK (limit_microusd >= 1 AND limit_microusd <= 9000000000000000),
  warn_pct        INTEGER NOT NULL DEFAULT 80 CHECK (warn_pct >= 1 AND warn_pct <= 100),
  enabled         BOOLEAN NOT NULL DEFAULT true,
  created_by      TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- scope 与 project_id 互相咬合：workspace 级不挂项目，project 级必须挂。
  CONSTRAINT budget_scope_project_chk CHECK (
    (scope = 'workspace' AND project_id IS NULL) OR
    (scope = 'project' AND project_id IS NOT NULL)
  ),
  -- 复合 FK 沿用 project(workspace_id,id) 的租户键口径（与 issue.project_id 同手法）；
  -- workspace 级 project_id 为 NULL，FK 天然不约束。
  CONSTRAINT budget_project_fk FOREIGN KEY (workspace_id, project_id)
    REFERENCES project (workspace_id, id)
);

-- 一个作用域一个预算：PG 的 UNIQUE 把 NULL 视为互不相同，project_id 可空时
-- 普通 UNIQUE 挡不住重复的 workspace 级行，改用两个部分唯一索引分别收口。
CREATE UNIQUE INDEX budget_ws_uk ON budget (workspace_id, period) WHERE scope = 'workspace';
CREATE UNIQUE INDEX budget_project_uk ON budget (workspace_id, project_id, period) WHERE scope = 'project';

CREATE TABLE budget_alert (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  budget_id       TEXT NOT NULL REFERENCES budget(id) ON DELETE CASCADE,
  -- monthly 存当期 UTC 月初，total 固定存 epoch（'1970-01-01'，全量期只有一个键）；
  -- 存时刻而不是月份字符串，ledger 与 spend 查询共用同一个时间边界。
  period_start    TIMESTAMPTZ NOT NULL,
  level           TEXT NOT NULL CHECK (level IN ('warn','over')),
  spent_microusd  BIGINT NOT NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (budget_id, period_start, level)
);
CREATE INDEX budget_alert_ws_idx ON budget_alert (workspace_id, budget_id, period_start);

-- 预算消耗按 run.created_at 划期；idx_run_state 不覆盖这个形状，单独建。
CREATE INDEX run_ws_created_idx ON run (workspace_id, created_at);
