-- ---- tickets -------------------------------------------------------------------

-- name: NextTicketNumber :one
UPDATE organizations SET ticket_seq = ticket_seq + 1
WHERE id = $1
RETURNING ticket_seq;

-- name: CreateTicket :one
INSERT INTO tickets (organization_id, number, subject, description, priority, category_id, team_id,
                     assignee_id, contact_id, conversation_id, created_by, first_response_due_at, resolution_due_at)
VALUES ($1, $2, $3, $4, $5, sqlc.narg(category_id), sqlc.narg(team_id), sqlc.narg(assignee_id),
        sqlc.narg(contact_id), sqlc.narg(conversation_id), sqlc.narg(created_by),
        sqlc.narg(first_response_due_at), sqlc.narg(resolution_due_at))
RETURNING *;

-- name: GetTicketByNumber :one
SELECT t.*,
       coalesce(c.name, '')::text  AS category_name,
       coalesce(tm.name, '')::text AS team_name,
       coalesce(u.name, '')::text  AS assignee_name,
       coalesce(ct.name, '')::text AS contact_name,
       coalesce(cb.name, '')::text AS created_by_name
FROM tickets t
LEFT JOIN ticket_categories c ON c.id = t.category_id
LEFT JOIN teams tm ON tm.id = t.team_id
LEFT JOIN users u ON u.id = t.assignee_id
LEFT JOIN contacts ct ON ct.id = t.contact_id
LEFT JOIN users cb ON cb.id = t.created_by
WHERE t.organization_id = $1 AND t.number = $2;

-- name: GetTicket :one
SELECT * FROM tickets WHERE id = $1;

-- name: ListTickets :many
-- view: mine, unassigned, open (open and pending), breached, done (resolved
-- and closed). search matches the number or the subject.
SELECT t.*,
       coalesce(c.name, '')::text  AS category_name,
       coalesce(u.name, '')::text  AS assignee_name,
       coalesce(ct.name, '')::text AS contact_name
FROM tickets t
LEFT JOIN ticket_categories c ON c.id = t.category_id
LEFT JOIN users u ON u.id = t.assignee_id
LEFT JOIN contacts ct ON ct.id = t.contact_id
WHERE t.organization_id = sqlc.arg(organization_id)
  AND CASE sqlc.arg(view)::text
        WHEN 'mine' THEN t.assignee_id = sqlc.arg(user_id)::uuid AND t.status IN ('open', 'pending')
        WHEN 'unassigned' THEN t.assignee_id IS NULL AND t.status IN ('open', 'pending')
        WHEN 'breached' THEN t.status IN ('open', 'pending')
             AND (t.first_response_breached_at IS NOT NULL OR t.resolution_breached_at IS NOT NULL)
        WHEN 'done' THEN t.status IN ('resolved', 'closed')
        WHEN 'approvals' THEN t.approval = 'pending' AND t.status IN ('open', 'pending')
        ELSE t.status IN ('open', 'pending')
      END
  AND (sqlc.arg(search)::text = ''
       OR t.number::text = ltrim(sqlc.arg(search)::text, '#')
       OR t.subject ILIKE '%' || sqlc.arg(search)::text || '%')
ORDER BY CASE WHEN sqlc.arg(view)::text = 'done' THEN NULL ELSE coalesce(t.first_response_due_at, t.resolution_due_at) END NULLS LAST,
         t.created_at DESC
LIMIT 200;

-- name: CountTickets :one
SELECT count(*) FILTER (WHERE assignee_id = sqlc.arg(user_id)::uuid AND status IN ('open', 'pending')) AS mine,
       count(*) FILTER (WHERE assignee_id IS NULL AND status IN ('open', 'pending'))                AS unassigned,
       count(*) FILTER (WHERE status IN ('open', 'pending'))                                       AS open,
       count(*) FILTER (WHERE status IN ('open', 'pending')
                        AND (first_response_breached_at IS NOT NULL OR resolution_breached_at IS NOT NULL)) AS breached,
       count(*) FILTER (WHERE approval = 'pending' AND status IN ('open', 'pending'))              AS approvals
FROM tickets
WHERE organization_id = sqlc.arg(organization_id);

-- name: UpdateTicketFields :one
UPDATE tickets
SET subject = $2, priority = $3, category_id = sqlc.narg(category_id), team_id = sqlc.narg(team_id),
    assignee_id = sqlc.narg(assignee_id)
WHERE id = $1
RETURNING *;

-- name: SetTicketStatus :one
UPDATE tickets
SET status = $2, pending_since = sqlc.narg(pending_since), resolved_at = sqlc.narg(resolved_at),
    closed_at = sqlc.narg(closed_at), resolution_due_at = sqlc.narg(resolution_due_at)
WHERE id = $1
RETURNING *;

-- name: SetTicketDue :exec
-- After a priority change, or when SLA targets are recalculated.
UPDATE tickets
SET first_response_due_at = sqlc.narg(first_response_due_at), resolution_due_at = sqlc.narg(resolution_due_at),
    sla_warned_at = NULL
WHERE id = $1;

-- name: MarkTicketResponded :exec
UPDATE tickets SET first_responded_at = now()
WHERE id = $1 AND first_responded_at IS NULL;

-- name: MarkConversationTicketsResponded :many
-- An agent replied to the customer in the ticket's conversation.
UPDATE tickets SET first_responded_at = now()
WHERE conversation_id = $1 AND first_responded_at IS NULL AND status IN ('open', 'pending')
RETURNING id;

-- name: ListTicketsForContact :many
SELECT * FROM tickets
WHERE contact_id = $1
ORDER BY created_at DESC
LIMIT 20;

-- name: ListTicketsForConversation :many
SELECT * FROM tickets
WHERE conversation_id = $1
ORDER BY created_at DESC;

-- name: FindContactTicket :one
-- For the customer's own "#1042" lookup: only their tickets.
SELECT * FROM tickets
WHERE organization_id = $1 AND number = $2 AND contact_id = $3;

-- ---- SLA ---------------------------------------------------------------------

-- name: ListSLAPolicies :many
SELECT * FROM sla_policies WHERE organization_id = $1;

-- name: UpsertSLAPolicy :exec
INSERT INTO sla_policies (organization_id, priority, first_response_minutes, resolution_minutes)
VALUES ($1, $2, $3, $4)
ON CONFLICT (organization_id, priority)
DO UPDATE SET first_response_minutes = excluded.first_response_minutes, resolution_minutes = excluded.resolution_minutes;

-- name: ListSLADue :many
-- Active tickets with a target that is due by the given time and not yet
-- warned about or breached. Pending tickets wait on the customer, so their
-- resolution target is paused.
SELECT * FROM tickets
WHERE status IN ('open', 'pending')
  AND (
    (first_responded_at IS NULL AND first_response_breached_at IS NULL AND first_response_due_at <= sqlc.arg(until))
    OR (status = 'open' AND resolution_breached_at IS NULL AND resolution_due_at <= sqlc.arg(until))
  )
LIMIT 500;

-- name: MarkSLAWarned :exec
UPDATE tickets SET sla_warned_at = now() WHERE id = $1;

-- name: MarkFirstResponseBreached :exec
UPDATE tickets SET first_response_breached_at = now() WHERE id = $1;

-- name: MarkResolutionBreached :exec
UPDATE tickets SET resolution_breached_at = now() WHERE id = $1;

-- name: CloseResolvedTickets :many
-- Resolved tickets close by themselves after a while.
UPDATE tickets SET status = 'closed', closed_at = now()
WHERE status = 'resolved' AND resolved_at < sqlc.arg(before)
RETURNING id, organization_id;

-- ---- events --------------------------------------------------------------------

-- name: CreateTicketEvent :exec
INSERT INTO ticket_events (organization_id, ticket_id, kind, author_id, body)
VALUES ($1, $2, $3, sqlc.narg(author_id), $4);

-- name: ListTicketEvents :many
SELECT e.*, coalesce(u.name, '')::text AS author_name
FROM ticket_events e
LEFT JOIN users u ON u.id = e.author_id
WHERE e.ticket_id = $1
ORDER BY e.id;

-- ---- categories ----------------------------------------------------------------

-- name: ListTicketCategories :many
SELECT * FROM ticket_categories WHERE organization_id = $1 ORDER BY name;

-- name: CreateTicketCategory :one
INSERT INTO ticket_categories (organization_id, name)
VALUES ($1, $2)
ON CONFLICT (organization_id, name) DO UPDATE SET name = excluded.name
RETURNING *;

-- name: DeleteTicketCategory :execrows
DELETE FROM ticket_categories WHERE id = $1 AND organization_id = $2;

-- ---- notifications ---------------------------------------------------------------

-- name: CreateNotification :exec
INSERT INTO notifications (organization_id, user_id, body, url)
VALUES ($1, $2, $3, $4);

-- name: ListNotifications :many
SELECT * FROM notifications
WHERE user_id = $1
ORDER BY created_at DESC
LIMIT 50;

-- name: CountUnreadNotifications :one
SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL;

-- name: MarkNotificationsRead :exec
UPDATE notifications SET read_at = now() WHERE user_id = $1 AND read_at IS NULL;

-- name: ListSupervisors :many
-- Who hears about breached targets besides the assignee.
SELECT * FROM users
WHERE organization_id = $1 AND status = 'active' AND role IN ('admin', 'supervisor');

-- name: ListTeamMemberUsers :many
SELECT u.* FROM users u
JOIN team_members m ON m.user_id = u.id
WHERE m.team_id = $1 AND u.status = 'active';

-- name: GetTicketCategory :one
SELECT * FROM ticket_categories WHERE id = $1 AND organization_id = $2;
