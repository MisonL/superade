-- MISON-39 返修 down：回滚 0018。先删投递表（引用 gate_review_request / pr_ref 行），
-- 再摘 agent.harness 与 project.verifier_agent_id。
DROP INDEX IF EXISTS gate_pr_delivery_due_idx;
DROP INDEX IF EXISTS gate_pr_delivery_request_once;
DROP TABLE IF EXISTS gate_pr_delivery;

ALTER TABLE project
  DROP CONSTRAINT IF EXISTS project_verifier_agent_fk;
ALTER TABLE project DROP COLUMN IF EXISTS verifier_agent_id;
ALTER TABLE agent DROP COLUMN IF EXISTS harness;
