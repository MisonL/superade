-- MISON-39（ADR-019）验收门分级：关键路径判定快照 + Verifier 第二路评审请求。
-- expand-only：新表 + pr_ref 可空新列，旧行/旧代码不受影响；down 完整回滚。
--
-- pr_ref.gate_class：登记 PR 时服务端按 CriticalPathCatalog 对 PR 变更文件判定后
--   落库的快照（standard|critical|unknown）。unknown = 拿不到变更清单（VCS 不可达或
--   host 不支持 diff），合并门按 critical 口径 fail closed——宁可多一道评审/降级留痕，
--   不可让 authz/迁移/状态机/验签/发版这类高风险面裸奔。
-- gate_categories：命中的关键路径类别（JSONB 字符串数组，取值为 domain 枚举的
--   关键路径类别；类别集以 CriticalPathCatalog 为准，MISON-52 起含 critical_dependency）。
-- gate_classified_at：判定时间；head 变更后随重复登记重写。
--
-- gate_review_request：第二路评审的完整生命周期（请求→结论/降级）。一条 PR 允许多轮
--   （修复推新 head 后重开），部分唯一索引保证同一 PR 同时至多一条 pending：
--   重开时旧 pending 在同事务置 stale，不静默覆盖。state 携带结论值，requested_at
--   是 60 分钟降级窗口的计时起点；downgrade 发生时 rework_issue_id 指向自动创建的
--   返工单（缺口挂回去，见 ADR-019 决策 3）。
-- finding：Verifier 报告的该轮最高发现级别（none|P0|P1|P2|P3）；mergeable + P0/P1
--   在写入侧即拒（P0/P1 清零仍是合并前置）。
CREATE TABLE gate_review_request (
  id                TEXT PRIMARY KEY,
  workspace_id      TEXT NOT NULL REFERENCES workspace(id),
  pr_id             TEXT NOT NULL REFERENCES pr_ref(id),
  run_id            TEXT NOT NULL DEFAULT '',
  issue_id          TEXT NOT NULL DEFAULT '',
  requester_type    TEXT NOT NULL CHECK (requester_type IN ('user','agent')),
  requester_id      TEXT NOT NULL,
  verifier_agent_id TEXT NOT NULL,
  head_sha          TEXT NOT NULL,
  categories        JSONB NOT NULL DEFAULT '[]'::jsonb,
  state             TEXT NOT NULL CHECK (state IN
                      ('pending','mergeable','merge_after_fixes','not_mergeable','downgraded','stale')),
  finding           TEXT CHECK (finding IN ('none','P0','P1','P2','P3')),
  reason            TEXT NOT NULL DEFAULT '',
  requested_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at        TIMESTAMPTZ,
  downgraded_at     TIMESTAMPTZ,
  rework_issue_id   TEXT
);

CREATE UNIQUE INDEX gate_request_pending_once
  ON gate_review_request(pr_id) WHERE state = 'pending';
CREATE INDEX gate_request_ws_pr
  ON gate_review_request(workspace_id, pr_id);

ALTER TABLE pr_ref
  ADD COLUMN gate_class        TEXT CHECK (gate_class IN ('standard','critical','unknown')),
  ADD COLUMN gate_categories   JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN gate_classified_at TIMESTAMPTZ;
