-- name: ListTicketProcesses :many
SELECT p.*, c.name AS category_name
FROM ticket_processes p
JOIN ticket_categories c ON c.id = p.category_id
WHERE p.organization_id = $1
ORDER BY c.name;

-- name: GetTicketProcess :one
SELECT * FROM ticket_processes WHERE id = $1 AND organization_id = $2;

-- name: GetProcessForCategory :one
SELECT * FROM ticket_processes WHERE category_id = $1;

-- name: CreateTicketProcess :one
INSERT INTO ticket_processes (organization_id, category_id, name, stages)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: UpdateTicketProcess :one
UPDATE ticket_processes SET category_id = $3, name = $4, stages = $5
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: DeleteTicketProcess :execrows
DELETE FROM ticket_processes WHERE id = $1 AND organization_id = $2;

-- name: StartTicketProcess :one
UPDATE tickets
SET process = $2, stage = 0, stage_started_at = now(), stage_due_at = sqlc.narg(stage_due_at),
    stage_warned_at = NULL, checklist_done = '{}', approval = '', approval_by = NULL, approval_at = NULL
WHERE id = $1
RETURNING *;

-- name: SetTicketStage :one
UPDATE tickets
SET stage = $2, stage_started_at = now(), stage_due_at = sqlc.narg(stage_due_at), stage_warned_at = NULL,
    checklist_done = '{}', approval = '', approval_by = NULL, approval_at = NULL
WHERE id = $1
RETURNING *;

-- name: SetTicketChecklist :exec
UPDATE tickets SET checklist_done = $2 WHERE id = $1;

-- name: SetTicketApproval :one
UPDATE tickets SET approval = $2, approval_by = sqlc.narg(approval_by), approval_at = now()
WHERE id = $1
RETURNING *;

-- name: ListStageOverdue :many
SELECT * FROM tickets
WHERE process IS NOT NULL AND status IN ('open', 'pending') AND stage_due_at IS NOT NULL
  AND stage_due_at <= $1 AND stage_warned_at IS NULL
LIMIT 500;

-- name: MarkStageWarned :exec
UPDATE tickets SET stage_warned_at = now() WHERE id = $1;
