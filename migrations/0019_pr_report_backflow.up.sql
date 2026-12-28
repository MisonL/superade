-- MISON-43：daemon 上报 pr.created 接通 PR 生命周期 + 状态回流。
-- expand-only：pr_ref 新列全部可空或带安全默认值、新增队列表；旧行旧代码不受影响，
-- down 完整回滚。
--
-- pr_ref.source：PR 生命周期记录的写入面来源。rest = agent 经 POST /runs/{id}/pr
--   自登记（MISON-11 既有路径）；daemon = daemon 在 push 分支并开 PR 后经 WS
--   pr.created 上报（带租约围栏与流内 seq 去重）。'来历'进列而不是只进审计：
--   issue/回放要稳定回答"这条 PR 记录是谁写进来的"。
-- pr_ref.ci_state / merge_status：状态回流的可信源快照（服务端从 VCS 读回，
--   agent 自报不进这里——pr.created 帧结构里根本没有状态字段）。
--   ci_state ∈ success|failed|running|missing；merge_status 沿用托管侧词表
--   （GitLab can_be_merged / cannot_be_merged / unchecked；Gitee 由 mergeable
--   布尔归一）。空 = 还没回读过，区别于"回读过但托管没给"。
-- pr_ref.gate_request_due：关键路径（critical|unknown）PR 在登记时 run 还未进
--   review 的延迟触发标记——MISON-39 的第二路评审请求绑定"带证据的产出"，
--   pr.created 早于 run.done 是正常时序，请求在 run 进 review 的事务里补发。
-- pr_ref.synced_at：最近一次服务端读回时间（回流新鲜度，看板与排障用）。
--
-- pr_sync_job：入站回调驱动的读回队列。webhook 只是"去看看"的提示（不可信输入
--   只触发读回，不携带事实）；事实在 SyncPRStatus 的 VCS 回读里产生。
--   (repo_id, pending) 唯一索引把同仓短时间的事件风暴合并成一条任务；
--   attempts/available_at 退避与 gate_pr_delivery 同口径。
ALTER TABLE pr_ref
  ADD COLUMN source TEXT NOT NULL DEFAULT 'rest'
    CHECK (source IN ('rest','daemon')),
  ADD COLUMN ci_state TEXT CHECK (ci_state IN ('success','failed','running','missing')),
  ADD COLUMN merge_status TEXT CHECK (merge_status IN ('can_be_merged','cannot_be_merged','unchecked')),
  ADD COLUMN gate_request_due BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN synced_at TIMESTAMPTZ;

CREATE TABLE pr_sync_job (
  id           TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL REFERENCES workspace(id),
  repo_id      TEXT NOT NULL REFERENCES repo(id),
  state        TEXT NOT NULL DEFAULT 'pending'
    CHECK (state IN ('pending','inflight','done','failed')),
  attempts     INTEGER NOT NULL DEFAULT 0,
  available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_error   TEXT,
  done_at      TIMESTAMPTZ,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 同仓至多一条待执行任务（事件风暴合并）。
CREATE UNIQUE INDEX pr_sync_job_repo_pending ON pr_sync_job (repo_id) WHERE state = 'pending';
-- 到点扫描（pump）。
CREATE INDEX pr_sync_job_due_idx ON pr_sync_job (available_at, id)
  WHERE state IN ('pending','inflight');
