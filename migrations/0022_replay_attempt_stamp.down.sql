-- MISON-49 down：摘掉 run_event.attempt 与 review_decision.attempt。
ALTER TABLE run_event DROP COLUMN IF EXISTS attempt;
ALTER TABLE review_decision DROP COLUMN IF EXISTS attempt;
