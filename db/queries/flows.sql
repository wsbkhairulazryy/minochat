-- name: ListChatFlows :many
SELECT * FROM chat_flows WHERE organization_id = $1 ORDER BY position, created_at;

-- name: ListEnabledChatFlows :many
SELECT * FROM chat_flows WHERE organization_id = $1 AND enabled ORDER BY position, created_at;

-- name: GetChatFlow :one
SELECT * FROM chat_flows WHERE id = $1 AND organization_id = $2;

-- name: CountChatFlows :one
SELECT count(*) FROM chat_flows WHERE organization_id = $1;

-- name: CreateChatFlow :one
INSERT INTO chat_flows (organization_id, name, enabled, trigger, keywords, channel, steps, position, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7,
        (SELECT coalesce(max(position), 0) + 1 FROM chat_flows f WHERE f.organization_id = $1), sqlc.narg(created_by))
RETURNING *;

-- name: UpdateChatFlow :one
UPDATE chat_flows
SET name = $3, enabled = $4, trigger = $5, keywords = $6, channel = $7, steps = $8
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: SetChatFlowEnabled :exec
UPDATE chat_flows SET enabled = $3 WHERE id = $1 AND organization_id = $2;

-- name: DeleteChatFlow :execrows
DELETE FROM chat_flows WHERE id = $1 AND organization_id = $2;

-- name: CountChatFlowStart :exec
UPDATE chat_flows SET started_count = started_count + 1 WHERE id = $1;

-- name: CountChatFlowEnd :exec
UPDATE chat_flows
SET finished_count = finished_count + CASE WHEN sqlc.arg(handover)::boolean THEN 0 ELSE 1 END,
    handover_count = handover_count + CASE WHEN sqlc.arg(handover)::boolean THEN 1 ELSE 0 END
WHERE id = $1;

-- name: SetConversationFlow :exec
-- The customer is in a flow: the chat menu answers, like the AI assistant would.
UPDATE conversations
SET flow_id = $2, flow_step = $3, flow_vars = $4, flow_tries = $5, flow_at = now(), bot_active = true
WHERE id = $1;

-- name: ClearConversationFlow :exec
UPDATE conversations SET flow_id = NULL, flow_step = '', flow_vars = '{}', flow_tries = 0, flow_at = NULL
WHERE id = $1;

-- name: FinishConversationFlow :exec
-- The flow ended: the AI assistant carries on if it's on; the customer's question was answered.
UPDATE conversations
SET flow_id = NULL, flow_step = '', flow_vars = '{}', flow_tries = 0, flow_at = NULL,
    bot_active = sqlc.arg(bot_active), waiting_since = NULL
WHERE id = $1;

-- name: HandOverFromFlow :exec
UPDATE conversations
SET flow_id = NULL, flow_step = '', flow_vars = '{}', flow_tries = 0, flow_at = NULL,
    bot_active = false, handoff_reason = 'flow', handed_over_at = coalesce(handed_over_at, now()),
    waiting_since = coalesce(waiting_since, now())
WHERE id = $1;

-- name: GetConversationForUpdate :one
SELECT * FROM conversations WHERE id = $1 FOR UPDATE;
