-- 0012 的反向脚本：contract。
-- 按 kind 细分的静音行在回收成 (workspace,user,channel) 主键时会互相撞键，
-- 先删掉细分行、只保留 '*' 通配行，再恢复旧主键，保证 down 不因数据而失败。
DELETE FROM user_notify_pref WHERE kind <> '*';
ALTER TABLE user_notify_pref
  DROP CONSTRAINT user_notify_pref_pkey;
ALTER TABLE user_notify_pref
  ADD PRIMARY KEY (workspace_id, user_id, channel);
ALTER TABLE user_notify_pref
  DROP COLUMN kind;
DROP INDEX IF EXISTS notification_inbox_idx;
ALTER TABLE notification
  DROP COLUMN ref;
