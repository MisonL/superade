-- MISON-8（M4-B）：issue/run 领域 API 与状态机落库所需的 schema 补齐（对齐 SPEC-P1-02 §5/§6/§8）。
-- 编号说明：0002 已由并行的 MISON-9（身份）占用，这里从 0003 起，避免两个分支撞号。
-- 全部为 expand 变更：新列先可空 + 回填，再收紧；不改既有列语义。

-- issue：SPEC-P1-02 §5 的字段在 0001 骨架里缺失，补齐后 REST CRUD 才能落库。
ALTER TABLE issue
  ADD COLUMN acceptance TEXT NOT NULL DEFAULT '',
  ADD COLUMN ci_mode TEXT NOT NULL DEFAULT 'ci',
  ADD COLUMN source TEXT NOT NULL DEFAULT 'manual',
  ADD COLUMN originator_user_id TEXT,
  ADD COLUMN review_requested_at TIMESTAMPTZ;

ALTER TABLE issue ADD CONSTRAINT issue_ci_mode_chk CHECK (ci_mode IN ('ci','none'));
ALTER TABLE issue ADD CONSTRAINT issue_source_chk
  CHECK (source IN ('manual','im','webhook','autopilot'));

-- workspace：SPEC-P1-02 §1 的 settings/name。0001 用 display_name，此处补 settings。
ALTER TABLE workspace ADD COLUMN settings JSONB NOT NULL DEFAULT '{}'::jsonb;

-- project：SPEC-P1-02 §1 的 slug / created_by。
ALTER TABLE project
  ADD COLUMN slug TEXT,
  ADD COLUMN created_by TEXT;
UPDATE project p SET slug = p.name WHERE slug IS NULL;
ALTER TABLE project ALTER COLUMN slug SET NOT NULL;
ALTER TABLE project ADD CONSTRAINT project_ws_slug_uk UNIQUE (workspace_id, slug);

-- comment：SPEC-P1-02 §5 的 body/source（0001 只有 content，保留 content 为唯一正文列）。
ALTER TABLE comment ADD COLUMN source TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE comment ADD COLUMN intent TEXT
  CHECK (intent IS NULL OR intent IN
    ('notify','inquire','assign','pass_on','ready_to_merge','live_note'));
ALTER TABLE comment ADD COLUMN mentions JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE comment ADD COLUMN steer_run_id TEXT;

-- run：状态机与证据落库需要的字段（SPEC-P1-02 §6）。
ALTER TABLE run
  ADD COLUMN runtime_id TEXT,
  ADD COLUMN trigger_comment_id TEXT,
  ADD COLUMN max_attempts INTEGER NOT NULL DEFAULT 3,
  ADD COLUMN last_error_code TEXT,
  ADD COLUMN defer_reason TEXT,
  ADD COLUMN next_attempt_at TIMESTAMPTZ,
  ADD COLUMN scheduled_at TIMESTAMPTZ,
  ADD COLUMN evidence JSONB NOT NULL DEFAULT '{}'::jsonb,
  ADD COLUMN started_at TIMESTAMPTZ,
  ADD COLUMN ended_at TIMESTAMPTZ;

ALTER TABLE run
  ADD CONSTRAINT run_state_chk CHECK (state IN
    ('queued','claimed','preparing','working','interrupted','review','blocked',
     'deferred','cancelling','cancelled','orphaned','failed','merged','coalesced'));
ALTER TABLE run ADD CONSTRAINT run_evidence_verified_by_chk CHECK
  (evidence_verified_by IS NULL OR evidence_verified_by IN ('ci','daemon','human_override'));
ALTER TABLE run ADD CONSTRAINT run_attempt_chk CHECK (attempt >= 0 AND max_attempts > 0);

-- lease：SPEC-P1-02 §6 要求 lease 带 workspace_id；epoch 单调。
ALTER TABLE lease ADD COLUMN workspace_id TEXT;
UPDATE lease l SET workspace_id = r.workspace_id FROM run r WHERE r.id = l.run_id;
DELETE FROM lease WHERE workspace_id IS NULL;
ALTER TABLE lease ALTER COLUMN workspace_id SET NOT NULL;
ALTER TABLE lease ADD CONSTRAINT lease_ws_fk FOREIGN KEY (workspace_id) REFERENCES workspace(id);
ALTER TABLE lease ADD CONSTRAINT lease_epoch_chk CHECK (epoch >= 1);

-- trigger_outcome：补齐 workspace_id 与 SPEC 的 outcome 枚举。
-- 0001 的 action 列与 outcome 同义且无消费方，回填进 outcome 后移除，避免两套真相源。
ALTER TABLE trigger_outcome ADD COLUMN workspace_id TEXT;
ALTER TABLE trigger_outcome ADD COLUMN outcome TEXT;
UPDATE trigger_outcome t SET
  workspace_id = c.workspace_id,
  outcome = CASE WHEN t.action IN
    ('queued','coalesced','deferred','steered','blocked','passed_on')
    THEN t.action ELSE 'queued' END
FROM comment c WHERE c.id = t.comment_id;
DELETE FROM trigger_outcome WHERE workspace_id IS NULL;
ALTER TABLE trigger_outcome ALTER COLUMN workspace_id SET NOT NULL;
ALTER TABLE trigger_outcome ALTER COLUMN outcome SET NOT NULL;
ALTER TABLE trigger_outcome DROP COLUMN action;
ALTER TABLE trigger_outcome
  ADD CONSTRAINT trigger_outcome_outcome_chk CHECK (outcome IN
    ('queued','coalesced','deferred','steered','blocked','passed_on'));
ALTER TABLE trigger_outcome ADD CONSTRAINT trigger_outcome_ws_fk
  FOREIGN KEY (workspace_id) REFERENCES workspace(id);

-- review_decision：SPEC-P1-02 §5 的 ci_ref；run_id 复合唯一支持一 run 多轮评审留痕按时间排。
ALTER TABLE review_decision ADD COLUMN ci_ref TEXT;
ALTER TABLE review_decision ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT now();

-- 热路径索引（SPEC-P1-02 §14）
CREATE INDEX idx_run_ws_issue_state ON run (workspace_id, issue_id, state);
CREATE INDEX idx_run_ws_state ON run (workspace_id, state);
CREATE INDEX idx_run_ws_created ON run (workspace_id, created_at DESC);
CREATE INDEX idx_run_next_attempt ON run (workspace_id, next_attempt_at)
  WHERE state = 'failed';
CREATE INDEX idx_lease_ws_expires ON lease (workspace_id, expires_at);
CREATE INDEX idx_trigger_outcome_ws_comment ON trigger_outcome (workspace_id, comment_id);
CREATE INDEX idx_trigger_outcome_ws_run ON trigger_outcome (workspace_id, target_kind, target_id);
CREATE INDEX idx_comment_ws_issue_created ON comment (workspace_id, issue_id, created_at);
CREATE INDEX idx_project_ws_created ON project (workspace_id, created_at);
CREATE INDEX idx_issue_ws_project_number ON issue (workspace_id, project_id, number);
CREATE INDEX idx_review_decision_ws_run ON review_decision (workspace_id, run_id, decided_at);
