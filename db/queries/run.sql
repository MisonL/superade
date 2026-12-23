-- name: CreateRun :one
INSERT INTO run (id, workspace_id, issue_id, agent_id, unit_id, state, attempt, ci_mode, idempotency_key)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetRun :one
SELECT * FROM run
WHERE workspace_id = $1 AND id = $2;

-- name: GetRunByIdempotencyKey :one
SELECT * FROM run
WHERE workspace_id = $1 AND idempotency_key = $2;

-- name: ListRunsByIssue :many
SELECT * FROM run
WHERE workspace_id = $1 AND issue_id = $2
ORDER BY created_at;

-- name: UpdateRunState :one
UPDATE run
SET state = $3, updated_at = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;

-- name: AppendRunEvent :one
INSERT INTO run_event (run_id, seq, kind, payload)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: ListRunEvents :many
SELECT * FROM run_event
WHERE run_id = $1
ORDER BY seq;

-- name: SetRunEvidenceOverride :one
UPDATE run
SET evidence_verified_by = 'human_override',
    evidence_head_sha = COALESCE($3, evidence_head_sha),
    updated_at = now()
WHERE workspace_id = $1 AND id = $2
RETURNING *;
