-- 0003 的逆操作。顺序与 up 相反；trigger_outcome.action 由 outcome 回填后恢复。

DROP INDEX IF EXISTS idx_review_decision_ws_run;
DROP INDEX IF EXISTS idx_issue_ws_project_number;
DROP INDEX IF EXISTS idx_project_ws_created;
DROP INDEX IF EXISTS idx_comment_ws_issue_created;
DROP INDEX IF EXISTS idx_trigger_outcome_ws_run;
DROP INDEX IF EXISTS idx_trigger_outcome_ws_comment;
DROP INDEX IF EXISTS idx_lease_ws_expires;
DROP INDEX IF EXISTS idx_run_next_attempt;
DROP INDEX IF EXISTS idx_run_ws_created;
DROP INDEX IF EXISTS idx_run_ws_state;
DROP INDEX IF EXISTS idx_run_ws_issue_state;

ALTER TABLE trigger_outcome DROP CONSTRAINT IF EXISTS trigger_outcome_ws_fk;
ALTER TABLE trigger_outcome DROP CONSTRAINT IF EXISTS trigger_outcome_outcome_chk;
ALTER TABLE trigger_outcome ADD COLUMN action TEXT NOT NULL DEFAULT '';
UPDATE trigger_outcome SET action = outcome WHERE action = '';
ALTER TABLE trigger_outcome DROP COLUMN outcome;
ALTER TABLE trigger_outcome DROP COLUMN workspace_id;

ALTER TABLE comment
  DROP COLUMN IF EXISTS steer_run_id,
  DROP COLUMN IF EXISTS mentions,
  DROP COLUMN IF EXISTS intent,
  DROP COLUMN IF EXISTS source;

ALTER TABLE review_decision DROP COLUMN IF EXISTS created_at;
ALTER TABLE review_decision DROP COLUMN IF EXISTS ci_ref;

ALTER TABLE lease DROP CONSTRAINT IF EXISTS lease_epoch_chk;
ALTER TABLE lease DROP CONSTRAINT IF EXISTS lease_ws_fk;
ALTER TABLE lease DROP COLUMN workspace_id;

ALTER TABLE run DROP CONSTRAINT IF EXISTS run_attempt_chk;
ALTER TABLE run DROP CONSTRAINT IF EXISTS run_evidence_verified_by_chk;
ALTER TABLE run DROP CONSTRAINT IF EXISTS run_state_chk;
ALTER TABLE run
  DROP COLUMN runtime_id,
  DROP COLUMN trigger_comment_id,
  DROP COLUMN max_attempts,
  DROP COLUMN last_error_code,
  DROP COLUMN defer_reason,
  DROP COLUMN next_attempt_at,
  DROP COLUMN scheduled_at,
  DROP COLUMN evidence,
  DROP COLUMN started_at,
  DROP COLUMN ended_at;

ALTER TABLE project DROP CONSTRAINT IF EXISTS project_ws_slug_uk;
ALTER TABLE project DROP COLUMN IF EXISTS created_by;
ALTER TABLE project DROP COLUMN IF EXISTS slug;

ALTER TABLE workspace DROP COLUMN IF EXISTS settings;

ALTER TABLE issue DROP CONSTRAINT IF EXISTS issue_source_chk;
ALTER TABLE issue DROP CONSTRAINT IF EXISTS issue_ci_mode_chk;
ALTER TABLE issue
  DROP COLUMN IF EXISTS review_requested_at,
  DROP COLUMN IF EXISTS originator_user_id,
  DROP COLUMN IF EXISTS source,
  DROP COLUMN IF EXISTS ci_mode,
  DROP COLUMN IF EXISTS acceptance;
