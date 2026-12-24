-- MISON-11（M4-E）：run↔代码↔PR 生命周期（workspace_unit 每 run 工作副本 + pr_ref 归属 run）。
-- 全部是 expand 变更：只加可空列与索引，不改既有列语义；老数据（无 run 归属）保持可读。

-- 任务空间：每次认领为该 run 建独立 worktree/分支（ADR-010 §1）。
ALTER TABLE workspace_unit
  ADD COLUMN run_id TEXT REFERENCES run(id),
  ADD COLUMN repo_id TEXT REFERENCES repo(id),
  ADD COLUMN last_active_at TIMESTAMPTZ,
  ADD COLUMN recycled_at TIMESTAMPTZ;

-- 任务空间 kind 词表补齐 SPEC-P1-02 §4 的工作副本形态（worktree/checkout/env）；
-- 旧值 agent_task/chat/manual 保留（expand，老数据可读）。
ALTER TABLE workspace_unit DROP CONSTRAINT workspace_unit_kind_check;
ALTER TABLE workspace_unit ADD CONSTRAINT workspace_unit_kind_chk
  CHECK (kind IN ('agent_task','chat','manual','worktree','checkout','env'));

CREATE INDEX idx_workspace_unit_ws_run ON workspace_unit (workspace_id, run_id);
CREATE INDEX idx_workspace_unit_ws_status ON workspace_unit (workspace_id, status);

-- PR 回流：PR 归属发起它的 run；合并留痕（谁、何时）+ head_sha 是否经证据核验。
ALTER TABLE pr_ref
  ADD COLUMN run_id TEXT REFERENCES run(id),
  ADD COLUMN merged_at TIMESTAMPTZ,
  ADD COLUMN merged_by TEXT,
  ADD COLUMN head_sha_verified BOOLEAN NOT NULL DEFAULT false;

CREATE INDEX idx_pr_ref_ws_run ON pr_ref (workspace_id, run_id);
