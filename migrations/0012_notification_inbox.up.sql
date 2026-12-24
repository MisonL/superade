-- MISON-17（M5-B）：事件驱动站内通知 + Web 收件箱。
-- 在 0001 的 notification / user_notify_pref 上做 expand（SPEC-P1-02 §0 迁移规矩、§11 表定义）：
--   - notification.ref：事件指向与快照（issue_id/issue_number/issue_title/run_id/reason），
--     收件箱"跳到对应 issue/run"与列表渲染只读这一列，不再回查业务表；
--   - user_notify_pref.kind：静音粒度补成 (workspace, user, channel, kind)，与 SPEC §11 的
--     type 维度对齐；历史行回填 '*' 通配（保持"整渠道开关"原语义）。
ALTER TABLE notification
  ADD COLUMN ref JSONB NOT NULL DEFAULT '{}'::jsonb;

-- 收件箱主查询形态：(workspace_id, user_id) 定人，read 过滤未读，created_at 倒序翻页。
CREATE INDEX notification_inbox_idx ON notification (workspace_id, user_id, read, created_at DESC);

ALTER TABLE user_notify_pref
  ADD COLUMN kind TEXT NOT NULL DEFAULT '*';
ALTER TABLE user_notify_pref
  DROP CONSTRAINT user_notify_pref_pkey;
ALTER TABLE user_notify_pref
  ADD PRIMARY KEY (workspace_id, user_id, channel, kind);
