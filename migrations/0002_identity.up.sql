-- MISON-9 · M4-C 身份/多租户/授权：refresh 会话 + 邀请字段补齐（expand 阶段，兼容 0001）。
-- 约定同 0001：id TEXT(ULID)；时间 timestamptz；无破坏性变更。

CREATE TABLE auth_session (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL REFERENCES users(id),
  family       TEXT NOT NULL,
  token_hash   BYTEA NOT NULL UNIQUE,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at   TIMESTAMPTZ NOT NULL,
  revoked_at   TIMESTAMPTZ
);

CREATE INDEX auth_session_user_idx   ON auth_session(user_id);
CREATE INDEX auth_session_family_idx ON auth_session(family);

-- SPEC-P1-02 §1 对 invitation 的定义含 invited_by / expires_at；0001 落地时缺失，此处补齐。
ALTER TABLE invitation ADD COLUMN invited_by TEXT;
ALTER TABLE invitation ADD COLUMN expires_at TIMESTAMPTZ;
