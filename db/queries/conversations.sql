-- ---- contacts ---------------------------------------------------------------

-- name: FindContactByIdentity :one
SELECT c.* FROM contacts c
JOIN contact_identities i ON i.contact_id = c.id
WHERE i.organization_id = $1 AND i.channel = $2 AND i.external_id = $3;

-- name: CreateContact :one
INSERT INTO contacts (organization_id, name, email, phone)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: SetContactPhone :exec
UPDATE contacts SET phone = $2
WHERE id = $1 AND phone IS NULL;

-- name: CreateContactIdentity :exec
INSERT INTO contact_identities (organization_id, contact_id, channel, external_id)
VALUES ($1, $2, $3, $4);

-- name: GetContact :one
SELECT * FROM contacts
WHERE id = $1 AND organization_id = $2;

-- name: UpdateContactDetails :one
UPDATE contacts SET name = $3, email = $4
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: TouchContact :exec
UPDATE contacts SET last_seen_at = now()
WHERE id = $1;

-- name: ListContacts :many
-- Newest activity first; search matches name or email.
SELECT c.*,
       (SELECT count(*) FROM conversations v WHERE v.contact_id = c.id) AS conversation_count
FROM contacts c
WHERE c.organization_id = sqlc.arg(organization_id)
  AND (sqlc.arg(search)::text = ''
       OR c.name ILIKE '%' || sqlc.arg(search)::text || '%'
       OR c.email::text ILIKE '%' || sqlc.arg(search)::text || '%')
ORDER BY c.last_seen_at DESC
LIMIT 100;

-- ---- conversations ----------------------------------------------------------

-- name: GetLatestConversationForContact :one
SELECT * FROM conversations
WHERE contact_id = $1 AND channel = $2
ORDER BY created_at DESC
LIMIT 1;

-- name: CreateConversation :one
INSERT INTO conversations (organization_id, contact_id, channel, integration_id)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetConversation :one
SELECT c.*,
       ct.name                   AS contact_name,
       coalesce(ct.email, '')::text AS contact_email,
       coalesce(ct.phone, '')::text AS contact_phone,
       coalesce(u.name, '')::text   AS assignee_name,
       coalesce(t.name, '')::text   AS team_name
FROM conversations c
JOIN contacts ct ON ct.id = c.contact_id
LEFT JOIN users u ON u.id = c.assignee_id
LEFT JOIN teams t ON t.id = c.team_id
WHERE c.id = $1 AND c.organization_id = $2;

-- name: ListConversations :many
-- view is 'unassigned', 'mine', 'bot' or 'all'. Customers waiting longest come first.
-- Unassigned leaves out conversations the AI assistant is still answering.
-- team is '' (every team), 'none' (the general queue) or a team's id.
SELECT c.*,
       ct.name                   AS contact_name,
       coalesce(ct.email, '')::text AS contact_email,
       coalesce(u.name, '')::text   AS assignee_name,
       coalesce(t.name, '')::text   AS team_name
FROM conversations c
JOIN contacts ct ON ct.id = c.contact_id
LEFT JOIN users u ON u.id = c.assignee_id
LEFT JOIN teams t ON t.id = c.team_id
WHERE c.organization_id = sqlc.arg(organization_id)
  AND c.status = sqlc.arg(status)
  AND (sqlc.arg(team)::text = ''
       OR (sqlc.arg(team)::text = 'none' AND c.team_id IS NULL)
       OR c.team_id::text = sqlc.arg(team)::text)
  AND (sqlc.arg(view)::text = 'all'
       OR (sqlc.arg(view)::text = 'unassigned' AND c.assignee_id IS NULL AND NOT c.bot_active)
       OR (sqlc.arg(view)::text = 'bot' AND c.bot_active)
       OR (sqlc.arg(view)::text = 'mine' AND c.assignee_id = sqlc.arg(user_id)::uuid))
ORDER BY (c.waiting_since IS NULL), c.waiting_since, c.last_message_at DESC
LIMIT 200;

-- name: CountInbox :one
SELECT count(*) FILTER (WHERE assignee_id IS NULL AND NOT bot_active) AS unassigned,
       count(*) FILTER (WHERE assignee_id = sqlc.arg(user_id)::uuid)   AS mine,
       count(*) FILTER (WHERE bot_active)                             AS bot,
       count(*)                                                       AS all_open
FROM conversations
WHERE organization_id = sqlc.arg(organization_id) AND status = 'open';

-- name: ListContactConversations :many
SELECT * FROM conversations
WHERE contact_id = $1
ORDER BY created_at DESC
LIMIT 50;

-- name: RecordContactMessage :exec
-- sent_at (the app's clock) starts WhatsApp's 24-hour reply window.
UPDATE conversations
SET last_message_at = now(), last_message_preview = $2,
    waiting_since = coalesce(waiting_since, now()),
    last_contact_message_at = sqlc.arg(sent_at)
WHERE id = $1;

-- name: RecordAgentMessage :exec
-- An agent's reply ends the wait and assigns the conversation to them if nobody has it.
UPDATE conversations
SET last_message_at = now(), last_message_preview = $2, waiting_since = NULL,
    assignee_id = coalesce(assignee_id, sqlc.arg(user_id)::uuid),
    first_agent_reply_at = coalesce(first_agent_reply_at, now())
WHERE id = $1;

-- name: RecordAutoReply :exec
-- Automatic replies don't replace the customer's words as the preview.
-- sent_at comes from the app's clock, which also decides when to repeat it.
UPDATE conversations
SET last_auto_reply_at = sqlc.arg(sent_at)
WHERE id = $1;

-- name: SetConversationAssignee :exec
UPDATE conversations SET assignee_id = sqlc.narg(assignee_id)
WHERE id = $1;

-- name: CloseConversation :exec
UPDATE conversations SET status = 'closed', closed_at = now(), waiting_since = NULL
WHERE id = $1;

-- name: ReopenConversation :exec
UPDATE conversations SET status = 'open', closed_at = NULL
WHERE id = $1;

-- ---- messages ---------------------------------------------------------------

-- name: CreateMessage :one
INSERT INTO messages (organization_id, conversation_id, sender, sender_user_id, body,
                      external_id, delivery, media_kind, media_mime, media_filename,
                      media_remote, template_name, internal, ai_sources, options)
VALUES ($1, $2, $3, $4, $5,
        sqlc.narg(external_id), sqlc.narg(delivery), sqlc.arg(media_kind), sqlc.arg(media_mime),
        sqlc.arg(media_filename), sqlc.arg(media_remote), sqlc.arg(template_name),
        sqlc.arg(internal), coalesce(sqlc.narg(ai_sources)::jsonb, '[]'), coalesce(sqlc.narg(options)::text[], '{}'))
ON CONFLICT (organization_id, external_id) WHERE external_id IS NOT NULL DO NOTHING
RETURNING *;

-- name: GetMessage :one
SELECT * FROM messages
WHERE id = $1 AND organization_id = $2;

-- name: MarkMessageSent :exec
UPDATE messages SET external_id = $2, delivery = 'sent', delivery_error = ''
WHERE id = $1 AND (delivery IS NULL OR delivery IN ('pending', 'failed'));

-- name: MarkMessageFailed :exec
UPDATE messages SET delivery = 'failed', delivery_error = $2
WHERE id = $1;

-- name: MarkMessagePending :exec
UPDATE messages SET delivery = 'pending', delivery_error = ''
WHERE id = $1;

-- name: UpdateDeliveryByExternalID :one
-- Statuses can arrive out of order; never move backwards (read -> delivered).
UPDATE messages SET delivery = sqlc.arg(delivery), delivery_error = sqlc.arg(delivery_error)
WHERE organization_id = sqlc.arg(organization_id) AND external_id = sqlc.arg(external_id)
  AND (delivery IS NULL
       OR sqlc.arg(delivery)::delivery_status = 'failed'
       OR array_position('{pending,sent,delivered,read}'::delivery_status[], delivery)
          < array_position('{pending,sent,delivered,read}'::delivery_status[], sqlc.arg(delivery)::delivery_status))
RETURNING conversation_id;

-- name: SetMessageMedia :exec
UPDATE messages SET media_key = $2, media_mime = $3, media_remote = ''
WHERE id = $1;

-- name: ListMessages :many
-- The newest 200 messages, oldest first.
SELECT * FROM (
    SELECT m.*, coalesce(u.name, '')::text AS sender_name
    FROM messages m
    LEFT JOIN users u ON u.id = m.sender_user_id
    WHERE m.conversation_id = $1
    ORDER BY m.id DESC
    LIMIT 200
) recent
ORDER BY id;

-- ---- widget settings --------------------------------------------------------

-- name: UpdateWidgetSettings :one
UPDATE organizations SET widget_welcome = $2, widget_allowed_origins = $3
WHERE id = $1
RETURNING *;

-- name: GetContactIdentity :one
-- How to reach a contact on a channel (the WhatsApp number, for example).
SELECT external_id FROM contact_identities
WHERE contact_id = $1 AND channel = $2
ORDER BY created_at
LIMIT 1;

-- name: SetBotActive :exec
UPDATE conversations SET bot_active = $2, handoff_reason = $3
WHERE id = $1;

-- name: RecordBotMessage :exec
-- The assistant answered, so the customer isn't waiting for a person.
UPDATE conversations
SET last_message_at = now(), last_message_preview = $2, waiting_since = NULL
WHERE id = $1;

-- name: LatestContactMessageID :one
SELECT coalesce(max(id), 0)::bigint FROM messages
WHERE conversation_id = $1 AND sender = 'contact';
