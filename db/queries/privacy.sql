-- ---- privacy (PDPA) ---------------------------------------------------------

-- name: UpdatePrivacySettings :one
UPDATE organizations SET retention_days = $2, privacy_url = $3
WHERE id = $1
RETURNING *;

-- name: ListContactIdentities :many
SELECT channel, external_id, created_at FROM contact_identities
WHERE contact_id = $1
ORDER BY created_at;

-- name: ListContactMessages :many
-- Every message in the contact's conversations, for a data export.
SELECT m.conversation_id, m.sender, m.internal, m.body, m.media_kind, m.media_filename, m.created_at,
       coalesce(u.name, '')::text AS sender_name
FROM messages m
JOIN conversations c ON c.id = m.conversation_id
LEFT JOIN users u ON u.id = m.sender_user_id
WHERE c.contact_id = $1
ORDER BY m.id;

-- name: ListContactRatings :many
SELECT r.conversation_id, r.rating, r.created_at
FROM csat_responses r
JOIN conversations c ON c.id = r.conversation_id
WHERE c.contact_id = $1;

-- name: ListContactMediaKeys :many
SELECT m.media_key FROM messages m
JOIN conversations c ON c.id = m.conversation_id
WHERE c.contact_id = $1 AND m.media_key <> '';

-- name: AnonymiseContactTickets :execrows
-- Tickets stay for reports, without the customer's details.
UPDATE tickets
SET subject = 'Customer data deleted', description = '', contact_id = NULL, conversation_id = NULL
WHERE contact_id = $1;

-- name: DeleteContactTicketEvents :exec
-- Comments may hold personal details; only automatic history is kept.
DELETE FROM ticket_events e
USING tickets t
WHERE e.ticket_id = t.id AND t.contact_id = $1 AND e.kind IN ('comment', 'customer');

-- name: DeleteContact :execrows
-- Conversations, messages, identities and ratings go with it.
DELETE FROM contacts WHERE id = $1 AND organization_id = $2;

-- ---- retention -------------------------------------------------------------------

-- name: ListRetentionOrganizations :many
SELECT id, retention_days FROM organizations WHERE retention_days > 0;

-- name: ListExpiredConversations :many
-- Closed conversations with no activity since the cut-off.
SELECT id FROM conversations
WHERE organization_id = $1 AND status = 'closed' AND last_message_at < sqlc.arg(before)
LIMIT 1000;

-- name: ListConversationMediaKeys :many
SELECT media_key FROM messages WHERE conversation_id = $1 AND media_key <> '';

-- name: DeleteConversation :exec
DELETE FROM conversations WHERE id = $1;

-- name: AnonymiseConversationTickets :exec
UPDATE tickets SET conversation_id = NULL WHERE conversation_id = $1;

-- name: DeleteIdleContacts :execrows
-- Contacts left with no conversations and not seen since the cut-off.
DELETE FROM contacts c
WHERE c.organization_id = $1 AND c.last_seen_at < sqlc.arg(before)
  AND NOT EXISTS (SELECT 1 FROM conversations v WHERE v.contact_id = c.id);

-- name: DeleteOldTickets :execrows
DELETE FROM tickets
WHERE organization_id = $1 AND status = 'closed' AND closed_at < sqlc.arg(before);

-- ---- monitoring -----------------------------------------------------------------

-- name: LastBackup :one
SELECT * FROM backup_runs ORDER BY finished_at DESC LIMIT 1;

-- name: LastGoodBackup :one
SELECT * FROM backup_runs WHERE ok ORDER BY finished_at DESC LIMIT 1;

-- name: AlertDue :one
-- Claims the alert if it wasn't sent in the last day; false otherwise.
INSERT INTO system_alerts (kind, alerted_at) VALUES ($1, now())
ON CONFLICT (kind) DO UPDATE SET alerted_at = now()
WHERE system_alerts.alerted_at < now() - interval '23 hours'
RETURNING true;

-- name: ClearAlert :exec
DELETE FROM system_alerts WHERE kind = $1;

-- name: ListAdmins :many
SELECT * FROM users WHERE organization_id = $1 AND status = 'active' AND role = 'admin';

-- name: ListOrganizationIDs :many
SELECT id FROM organizations;
