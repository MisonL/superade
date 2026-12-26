-- MISON-39 返修（Verifier P1-3 / P2-4）：Verifier 身份与 harness 绑定 + 降级 PR 留痕持久投递。
-- expand-only：project/agent 各加一个可空列、新增 outbox 表；旧行旧代码不受影响，down 完整回滚。
--
-- project.verifier_agent_id：项目配置的 Verifier。gate.request 不再接受调用方任意
--   指定 verifier_agent_id——请求必须落到项目配置的 Verifier（未配置则拒绝请求，
--   关键路径不得走"自封评审人"的旁路）。
-- agent.harness：该代理实际运行的 harness 标识（claude-code / codex / qoder-cli 等）。
--   异构评审的判定依据：请求方与 Verifier 的 harness 都必须是已知值且互不相同，
--   否则"同 harness 自评"可以伪造第二路。
--
-- gate_pr_delivery：降级合并对 PR 的留痕评论改为事务内入队、事务外投递（复制
--   feishu_outbound 的 outbox 口径）。此前是合并事务提交前同步外呼：VCS merge 失败
--   回滚后，"已合并 + 已建返工单"的 PR 评论已经发出去了——留痕描述的是没发生的事。
--   现在投递行与降级状态、返工单同事务落库，只有远端合并确认可达后才由投递循环
--   发送；失败按 attempts/available_at 退避重试，触顶置 failed 留 last_error。
CREATE TABLE gate_pr_delivery (
  id               TEXT PRIMARY KEY,
  workspace_id     TEXT NOT NULL REFERENCES workspace(id),
  gate_request_id  TEXT NOT NULL REFERENCES gate_review_request(id),
  pr_id            TEXT NOT NULL REFERENCES pr_ref(id),
  body             TEXT NOT NULL,
  state            TEXT NOT NULL DEFAULT 'pending' CHECK (state IN
                     ('pending','inflight','sent','failed')),
  attempts         INTEGER NOT NULL DEFAULT 0,
  available_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_error       TEXT,
  sent_at          TIMESTAMPTZ,
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 一个降级请求至多一条留痕投递（幂等入队，重放不重复评论）。
CREATE UNIQUE INDEX gate_pr_delivery_request_once ON gate_pr_delivery (gate_request_id);
-- 投递循环到点扫描。
CREATE INDEX gate_pr_delivery_due_idx ON gate_pr_delivery (available_at, id)
  WHERE state IN ('pending','inflight');

ALTER TABLE project
  ADD COLUMN verifier_agent_id TEXT,
  ADD CONSTRAINT project_verifier_agent_fk
    FOREIGN KEY (workspace_id, verifier_agent_id) REFERENCES agent(workspace_id, id);

ALTER TABLE agent ADD COLUMN harness TEXT;
