-- 0002 回滚（contract 方向：先删新列再删表；顺序与 up 相反）。
ALTER TABLE invitation DROP COLUMN expires_at;
ALTER TABLE invitation DROP COLUMN invited_by;
DROP INDEX IF EXISTS auth_session_family_idx;
DROP INDEX IF EXISTS auth_session_user_idx;
DROP TABLE IF EXISTS auth_session;
