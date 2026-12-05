-- name: ListAutomationRules :many
SELECT * FROM automation_rules
WHERE organization_id = $1
ORDER BY position, created_at;

-- name: ListEnabledRulesForTrigger :many
SELECT * FROM automation_rules
WHERE organization_id = $1 AND trigger = $2 AND enabled
ORDER BY position, created_at;

-- name: ListEnabledTimedRules :many
SELECT * FROM automation_rules
WHERE enabled AND trigger IN ('customer_waiting', 'customer_silent')
ORDER BY position, created_at;

-- name: GetAutomationRule :one
SELECT * FROM automation_rules WHERE id = $1 AND organization_id = $2;

-- name: CountAutomationRules :one
SELECT count(*) FROM automation_rules WHERE organization_id = $1;

-- name: CreateAutomationRule :one
INSERT INTO automation_rules (organization_id, name, enabled, trigger, trigger_after, conditions, actions, position, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7,
        (SELECT coalesce(max(position), 0) + 1 FROM automation_rules r WHERE r.organization_id = $1), sqlc.narg(created_by))
RETURNING *;

-- name: UpdateAutomationRule :one
UPDATE automation_rules
SET name = $3, enabled = $4, trigger = $5, trigger_after = $6, conditions = $7, actions = $8
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: SetAutomationRuleEnabled :exec
UPDATE automation_rules SET enabled = $3 WHERE id = $1 AND organization_id = $2;

-- name: DeleteAutomationRule :execrows
DELETE FROM automation_rules WHERE id = $1 AND organization_id = $2;

-- name: RecordAutomationRun :exec
INSERT INTO automation_runs (organization_id, rule_id, conversation_id, ticket_id, ok, detail)
VALUES ($1, $2, sqlc.narg(conversation_id), sqlc.narg(ticket_id), $3, $4);

-- name: TouchAutomationRule :exec
UPDATE automation_rules SET run_count = run_count + 1, last_run_at = now() WHERE id = $1;

-- name: RuleRanForConversation :one
-- Whether the rule already ran for this conversation (since a time, for timed rules).
SELECT EXISTS (
    SELECT 1 FROM automation_runs
    WHERE rule_id = $1 AND conversation_id = $2 AND created_at >= sqlc.arg(since)
);

-- name: RuleRanForTicket :one
SELECT EXISTS (SELECT 1 FROM automation_runs WHERE rule_id = $1 AND ticket_id = $2);

-- name: ListAutomationRuns :many
SELECT r.id, r.rule_id, r.conversation_id, r.ticket_id, r.ok, r.detail, r.created_at,
       a.name AS rule_name,
       coalesce(ct.name, '')::text AS contact_name, c.contact_id,
       coalesce(t.number, 0)::bigint AS ticket_number
FROM automation_runs r
JOIN automation_rules a ON a.id = r.rule_id
LEFT JOIN conversations c ON c.id = r.conversation_id
LEFT JOIN contacts ct ON ct.id = c.contact_id
LEFT JOIN tickets t ON t.id = r.ticket_id
WHERE r.organization_id = $1
ORDER BY r.created_at DESC
LIMIT 50;

-- name: DeleteOldAutomationRuns :exec
DELETE FROM automation_runs WHERE created_at < now() - interval '90 days';

-- name: ListWaitingSince :many
-- Open conversations whose customer has waited for a person since before the time.
SELECT id, waiting_since FROM conversations
WHERE organization_id = $1 AND status = 'open' AND NOT bot_active
  AND waiting_since IS NOT NULL AND waiting_since <= sqlc.arg(before)
LIMIT 500;

-- name: ListSilentSince :many
-- Open conversations where the team replied last and the customer has been
-- quiet since before the time.
SELECT id, last_message_at FROM conversations
WHERE organization_id = $1 AND status = 'open' AND NOT bot_active
  AND waiting_since IS NULL AND first_agent_reply_at IS NOT NULL
  AND last_message_at <= sqlc.arg(before)
LIMIT 500;

-- name: LatestContactMessage :one
SELECT body FROM messages
WHERE conversation_id = $1 AND sender = 'contact'
ORDER BY id DESC LIMIT 1;

-- name: GetMessageBody :one
SELECT body FROM messages WHERE id = $1 AND conversation_id = $2;

-- name: AddConversationLabel :exec
UPDATE conversations SET labels = array_append(labels, sqlc.arg(label)::text)
WHERE id = $1 AND NOT (sqlc.arg(label)::text = ANY (labels));

-- name: SetContactLabels :exec
UPDATE contacts SET labels = $3 WHERE id = $1 AND organization_id = $2;

-- name: StopBot :exec
UPDATE conversations
SET bot_active = false, handoff_reason = 'automation', handed_over_at = coalesce(handed_over_at, now()),
    waiting_since = coalesce(waiting_since, now())
WHERE id = $1 AND bot_active;

-- name: ListRecentConversationIDs :many
-- For "test this rule": the latest conversations.
SELECT id FROM conversations WHERE organization_id = $1 ORDER BY last_message_at DESC LIMIT 20;

-- name: ListRecentTicketIDs :many
SELECT id FROM tickets WHERE organization_id = $1 ORDER BY created_at DESC LIMIT 20;

-- name: GetConversationRating :one
SELECT coalesce((SELECT rating FROM csat_responses WHERE conversation_id = $1 ORDER BY created_at DESC LIMIT 1), 0)::int;

-- name: SetConversationLabels :exec
UPDATE conversations SET labels = $3 WHERE id = $1 AND organization_id = $2;
