-- SuperADE P1a 建表 DDL（对齐 SPEC-P1-04 / SPEC-P1-02）。
-- 约定：id TEXT(ULID) 主键；所有租户表含 workspace_id 且复合外键回 workspace；
-- 时间 timestamptz；枚举用 TEXT + CHECK；审计 event 以 (workspace_id, seq) 为主键、禁改。

CREATE TABLE workspace (
  id              TEXT PRIMARY KEY,
  slug            TEXT NOT NULL UNIQUE,
  display_name    TEXT NOT NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ
);

CREATE TABLE users (
  id              TEXT PRIMARY KEY,
  email           TEXT NOT NULL UNIQUE,
  name            TEXT NOT NULL DEFAULT '',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE credential (
  id              TEXT PRIMARY KEY,
  user_id         TEXT NOT NULL REFERENCES users(id),
  kind            TEXT NOT NULL CHECK (kind IN ('password','oidc','token')),
  secret_id       TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE membership (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  user_id         TEXT NOT NULL REFERENCES users(id),
  role            TEXT NOT NULL CHECK (role IN ('owner','admin','member','readonly')),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, user_id)
);

CREATE TABLE invitation (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  email           TEXT NOT NULL,
  role            TEXT NOT NULL,
  token           TEXT NOT NULL UNIQUE,
  status          TEXT NOT NULL CHECK (status IN ('pending','accepted','revoked')) DEFAULT 'pending',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, email)
);

CREATE TABLE issue_status (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  key             TEXT NOT NULL,
  name            TEXT NOT NULL,
  category        TEXT NOT NULL CHECK (category IN ('unstarted','started','done','cancelled')),
  UNIQUE (workspace_id, key)
);

CREATE TABLE project (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  visibility      TEXT NOT NULL CHECK (visibility IN ('workspace','private')) DEFAULT 'workspace',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ,
  UNIQUE (workspace_id, id),
  UNIQUE (workspace_id, name)
);

CREATE TABLE project_member (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  project_id      TEXT NOT NULL,
  member_type     TEXT NOT NULL CHECK (member_type IN ('user','agent')),
  member_id       TEXT NOT NULL,
  role            TEXT NOT NULL CHECK (role IN ('owner','member','readonly')),
  FOREIGN KEY (workspace_id, project_id) REFERENCES project(workspace_id, id),
  UNIQUE (project_id, member_type, member_id)
);

CREATE TABLE repo (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  host_kind       TEXT NOT NULL CHECK (host_kind IN ('gitlab','gitee','codeup','coding','generic_http')),
  external_id     TEXT NOT NULL,
  clone_url       TEXT NOT NULL,
  default_branch  TEXT NOT NULL DEFAULT 'main',
  auth_secret_id  TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, id),
  UNIQUE (workspace_id, host_kind, external_id)
);

CREATE TABLE project_repo (
  project_id      TEXT NOT NULL,
  repo_id         TEXT NOT NULL,
  workspace_id    TEXT NOT NULL,
  PRIMARY KEY (project_id, repo_id),
  FOREIGN KEY (workspace_id, project_id) REFERENCES project(workspace_id, id),
  FOREIGN KEY (workspace_id, repo_id) REFERENCES repo(workspace_id, id)
);

CREATE TABLE repo_webhook (
  id              TEXT PRIMARY KEY,
  repo_id         TEXT NOT NULL REFERENCES repo(id),
  event_kinds     TEXT[] NOT NULL DEFAULT '{}',
  secret_ref      TEXT,
  sign_algo       TEXT NOT NULL DEFAULT 'hmac-sha256',
  header_name     TEXT NOT NULL DEFAULT 'x-hub-signature-256',
  delivery_state  TEXT NOT NULL DEFAULT 'idle',
  last_verified_at TIMESTAMPTZ
);

CREATE TABLE integration (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  provider        TEXT NOT NULL CHECK (provider IN ('feishu','wecom','dingtalk','gitlab','gitee','slack')),
  config          JSONB NOT NULL DEFAULT '{}'::jsonb,
  secret_ref      TEXT,
  sign_algo       TEXT NOT NULL DEFAULT 'hmac-sha256',
  header_name     TEXT NOT NULL DEFAULT 'x-signature',
  status          TEXT NOT NULL DEFAULT 'unverified',
  verified_at     TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, provider)
);

CREATE TABLE external_event_dedup (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  provider        TEXT NOT NULL,
  external_event_id TEXT NOT NULL,
  received_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, provider, external_event_id)
);

CREATE TABLE pending_claim (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  provider        TEXT NOT NULL,
  external_user_id TEXT NOT NULL,
  payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
  status          TEXT NOT NULL CHECK (status IN ('pending','bound','dropped')) DEFAULT 'pending',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE external_identity (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  provider        TEXT NOT NULL,
  external_user_id TEXT NOT NULL,
  user_id         TEXT,
  verified_at     TIMESTAMPTZ,
  UNIQUE (workspace_id, provider, external_user_id),
  FOREIGN KEY (workspace_id, user_id) REFERENCES membership(workspace_id, user_id)
);

CREATE TABLE channel_binding (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  provider        TEXT NOT NULL,
  issue_id        TEXT NOT NULL,
  chat_id         TEXT NOT NULL,
  thread_id       TEXT,
  direction       TEXT NOT NULL DEFAULT 'in' CHECK (direction IN ('in','out')),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, provider, issue_id, chat_id, thread_id)
);

CREATE TABLE agent (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  runtime_id      TEXT,
  model           TEXT,
  instructions    TEXT NOT NULL DEFAULT '',
  visibility      TEXT NOT NULL CHECK (visibility IN ('workspace','private')) DEFAULT 'workspace',
  invoke_acl      JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ,
  UNIQUE (workspace_id, id),
  UNIQUE (workspace_id, name)
);

CREATE TABLE skill (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  revision        INTEGER NOT NULL DEFAULT 1,
  UNIQUE (workspace_id, id),
  UNIQUE (workspace_id, name)
);

CREATE TABLE agent_skill_binding (
  workspace_id    TEXT NOT NULL,
  agent_id        TEXT NOT NULL,
  skill_id        TEXT NOT NULL,
  PRIMARY KEY (agent_id, skill_id),
  FOREIGN KEY (workspace_id, agent_id) REFERENCES agent(workspace_id, id),
  FOREIGN KEY (workspace_id, skill_id) REFERENCES skill(workspace_id, id)
);

CREATE TABLE agent_reach_policy (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  agent_id        TEXT NOT NULL,
  repo_id         TEXT,
  env_scope       TEXT,
  allow_commands  TEXT[] NOT NULL DEFAULT '{}',
  deny_commands   TEXT[] NOT NULL DEFAULT '{}',
  FOREIGN KEY (workspace_id, agent_id) REFERENCES agent(workspace_id, id)
);

CREATE TABLE runtime (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  os              TEXT,
  arch            TEXT,
  capabilities    JSONB NOT NULL DEFAULT '{}'::jsonb,
  status          TEXT NOT NULL CHECK (status IN ('online','offline')) DEFAULT 'offline',
  last_heartbeat  TIMESTAMPTZ,
  UNIQUE (workspace_id, name)
);

CREATE TABLE runtime_secret (
  id              TEXT PRIMARY KEY,
  runtime_id      TEXT NOT NULL REFERENCES runtime(id),
  name            TEXT NOT NULL,
  secret_id       TEXT NOT NULL,
  UNIQUE (runtime_id, name)
);

CREATE TABLE workspace_unit (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  kind            TEXT NOT NULL CHECK (kind IN ('agent_task','chat','manual')) DEFAULT 'agent_task',
  branch          TEXT,
  path            TEXT,
  parent_unit_id  TEXT,
  status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','merged','abandoned','dirty')),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE unit_reference (
  unit_id         TEXT NOT NULL REFERENCES workspace_unit(id),
  external_url    TEXT NOT NULL,
  issue_key       TEXT,
  PRIMARY KEY (unit_id, external_url)
);

CREATE TABLE issue (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  number          BIGINT NOT NULL,
  title           TEXT NOT NULL,
  description     TEXT NOT NULL DEFAULT '',
  status          TEXT NOT NULL,
  assignee_type   TEXT CHECK (assignee_type IN ('none','user','agent','squad')),
  assignee_id     TEXT,
  project_id      TEXT,
  priority        TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ,
  UNIQUE (workspace_id, number),
  FOREIGN KEY (workspace_id, project_id) REFERENCES project(workspace_id, id)
);

CREATE TABLE issue_context (
  issue_id        TEXT PRIMARY KEY REFERENCES issue(id),
  workspace_id    TEXT NOT NULL,
  state           JSONB NOT NULL DEFAULT '{}'::jsonb,
  revision        INTEGER NOT NULL DEFAULT 1,
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE sub_issue (
  workspace_id    TEXT NOT NULL,
  parent_id       TEXT NOT NULL REFERENCES issue(id),
  child_id        TEXT NOT NULL REFERENCES issue(id),
  stage           INTEGER,
  UNIQUE (child_id)
);

CREATE TABLE blocker (
  workspace_id    TEXT NOT NULL,
  issue_id        TEXT NOT NULL REFERENCES issue(id),
  blocker_id      TEXT NOT NULL REFERENCES issue(id),
  PRIMARY KEY (issue_id, blocker_id)
);

CREATE TABLE comment (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  issue_id        TEXT NOT NULL REFERENCES issue(id),
  parent_id       TEXT,
  author_type     TEXT NOT NULL,
  author_id       TEXT NOT NULL,
  content         TEXT NOT NULL DEFAULT '',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ
);

CREATE TABLE trigger_outcome (
  id              TEXT PRIMARY KEY,
  comment_id      TEXT NOT NULL REFERENCES comment(id),
  intent          TEXT NOT NULL CHECK (intent IN ('notify','inquire','assign','pass_on','ready_to_merge','live_note')),
  target_kind     TEXT NOT NULL,
  target_id       TEXT NOT NULL,
  action          TEXT NOT NULL,
  reason_code     TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE review_decision (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  run_id          TEXT NOT NULL,
  reviewer_id     TEXT NOT NULL,
  decision        TEXT NOT NULL CHECK (decision IN ('approve','reject')),
  reason          TEXT NOT NULL DEFAULT '',
  head_sha        TEXT NOT NULL,
  decided_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE pr_ref (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  repo_id         TEXT NOT NULL REFERENCES repo(id),
  number          BIGINT NOT NULL,
  url             TEXT NOT NULL,
  head_sha        TEXT NOT NULL,
  base_sha        TEXT,
  review_state    TEXT NOT NULL DEFAULT 'open',
  merged          BOOLEAN NOT NULL DEFAULT false,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, repo_id, number)
);

CREATE TABLE run (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  issue_id        TEXT NOT NULL REFERENCES issue(id),
  agent_id        TEXT NOT NULL REFERENCES agent(id),
  unit_id         TEXT REFERENCES workspace_unit(id),
  state           TEXT NOT NULL,
  attempt         INTEGER NOT NULL DEFAULT 0,
  head_sha        TEXT,
  ci_mode         TEXT NOT NULL DEFAULT 'ci' CHECK (ci_mode IN ('ci','none')),
  evidence_verified_by TEXT,
  evidence_head_sha    TEXT,
  review_requested_at  TIMESTAMPTZ,
  idempotency_key TEXT NOT NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, id),
  UNIQUE (workspace_id, idempotency_key)
);

CREATE TABLE lease (
  run_id          TEXT PRIMARY KEY REFERENCES run(id),
  epoch           BIGINT NOT NULL DEFAULT 1,
  token           TEXT NOT NULL,
  runtime_id      TEXT,
  expires_at      TIMESTAMPTZ NOT NULL
);

CREATE TABLE run_event (
  run_id          TEXT NOT NULL REFERENCES run(id),
  seq             BIGINT NOT NULL,
  kind            TEXT NOT NULL,
  payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (run_id, seq)
);

CREATE TABLE run_usage (
  run_id          TEXT PRIMARY KEY REFERENCES run(id),
  model           TEXT,
  in_tok          BIGINT NOT NULL DEFAULT 0,
  out_tok         BIGINT NOT NULL DEFAULT 0,
  cost_microusd   BIGINT,
  unknown_cost    BOOLEAN NOT NULL DEFAULT false
);

CREATE TABLE event (
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  seq             BIGINT NOT NULL,
  ts              TIMESTAMPTZ NOT NULL,
  actor_type      TEXT NOT NULL,
  actor_id        TEXT NOT NULL,
  verb            TEXT NOT NULL,
  object_type     TEXT NOT NULL,
  object_id       TEXT NOT NULL,
  run_id          TEXT,
  reason          TEXT,
  payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
  prev_hash       BYTEA NOT NULL,
  hash            BYTEA NOT NULL,
  PRIMARY KEY (workspace_id, seq)
);

CREATE TABLE chain_head (
  workspace_id    TEXT PRIMARY KEY REFERENCES workspace(id),
  last_seq        BIGINT NOT NULL DEFAULT 0,
  last_hash       BYTEA NOT NULL
);

CREATE TABLE audit_checkpoint (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  seq             BIGINT NOT NULL,
  hash            BYTEA NOT NULL,
  anchored_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, seq)
);

CREATE TABLE notification (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  user_id         TEXT NOT NULL,
  kind            TEXT NOT NULL,
  channel         TEXT NOT NULL CHECK (channel IN ('inapp','feishu','email')) DEFAULT 'inapp',
  read            BOOLEAN NOT NULL DEFAULT false,
  archived_at     TIMESTAMPTZ,
  snooze_until    TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE user_notify_pref (
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  user_id         TEXT NOT NULL,
  channel         TEXT NOT NULL,
  enabled         BOOLEAN NOT NULL DEFAULT true,
  PRIMARY KEY (workspace_id, user_id, channel)
);

CREATE TABLE encryption_key (
  id              TEXT PRIMARY KEY,
  provider        TEXT NOT NULL CHECK (provider IN ('kms','local_file','env')),
  key_version     INTEGER NOT NULL,
  alg             TEXT NOT NULL DEFAULT 'AES-256-GCM',
  active          BOOLEAN NOT NULL DEFAULT true,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  rotated_at      TIMESTAMPTZ,
  UNIQUE (provider, key_version)
);

CREATE TABLE secret (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  ciphertext      BYTEA NOT NULL,
  key_id          TEXT NOT NULL REFERENCES encryption_key(id),
  scope           TEXT NOT NULL CHECK (scope IN ('credential','repo','integration','runtime','chain_key','model')),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, name)
);

CREATE TABLE model_provider (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL REFERENCES workspace(id),
  name            TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('openai_compat','anthropic_compat','custom')),
  base_url        TEXT NOT NULL,
  secret_id       TEXT,
  enabled         BOOLEAN NOT NULL DEFAULT true,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, name)
);

CREATE TABLE model_price (
  id              TEXT PRIMARY KEY,
  workspace_id    TEXT NOT NULL,
  model           TEXT NOT NULL,
  version         INTEGER NOT NULL,
  price_in        BIGINT NOT NULL,
  price_out       BIGINT NOT NULL,
  price_cache_read BIGINT,
  currency        TEXT NOT NULL DEFAULT 'USD',
  effective_from  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, model, version),
  FOREIGN KEY (workspace_id) REFERENCES workspace(id)
);

-- 索引（热路径）
CREATE INDEX idx_issue_ws_status ON issue (workspace_id, status);
CREATE INDEX idx_run_state ON run (workspace_id, state);
CREATE INDEX idx_event_ws_ts ON event (workspace_id, ts DESC);
CREATE INDEX idx_comment_issue ON comment (issue_id, created_at);
