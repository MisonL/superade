-- MISON-32（M3-C）：外部身份待认领队列的认领留痕列。
-- pending_claim expand 增列：绑定动作记录绑定人与绑定时间（事件脊柱另有完整留痕，
-- 但队列页要直接回答「谁在什么时候绑给了谁」，不应为列表回查审计表）。
-- status 语义不变：pending|bound|dropped；列仅在新值 bound 时有内容。
-- 两个索引服务认领队列的两条访问路径：按空间/状态取件倒序，非管理员的
-- 「与自己相关」可见性过滤（external_identity 按 user 反查）。

ALTER TABLE pending_claim ADD COLUMN claimed_by TEXT;
ALTER TABLE pending_claim ADD COLUMN claimed_at TIMESTAMPTZ;

CREATE INDEX pending_claim_ws_created_idx
  ON pending_claim (workspace_id, status, created_at DESC);
CREATE INDEX external_identity_user_idx
  ON external_identity (workspace_id, user_id);
