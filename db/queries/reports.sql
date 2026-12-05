-- Reports. Every query takes a period [from_at, to_at) and a channel
-- ('' for all). Times are in seconds.

-- name: MarkBotStarted :exec
UPDATE conversations SET bot_started = true WHERE id = $1;

-- name: MarkHandedOver :exec
UPDATE conversations SET handed_over_at = coalesce(handed_over_at, now()) WHERE id = $1;

-- name: MarkCSATRequested :exec
UPDATE conversations SET csat_requested_at = now() WHERE id = $1;

-- name: CreateCSATResponse :exec
INSERT INTO csat_responses (organization_id, conversation_id, agent_id, rating)
VALUES ($1, $2, sqlc.narg(agent_id), $3)
ON CONFLICT (conversation_id) DO NOTHING;

-- name: HasCSATResponse :one
SELECT EXISTS (SELECT 1 FROM csat_responses WHERE conversation_id = $1);

-- name: SetCSATEnabled :exec
UPDATE organizations SET csat_enabled = $2 WHERE id = $1;

-- name: ReportConversations :one
SELECT count(*)                                                        AS total,
       count(*) FILTER (WHERE channel = 'webchat')                     AS webchat,
       count(*) FILTER (WHERE channel = 'whatsapp')                    AS whatsapp,
       count(*) FILTER (WHERE bot_started)                             AS bot_started,
       count(*) FILTER (WHERE bot_started AND handoff_reason = '')     AS bot_only,
       count(*) FILTER (WHERE status = 'closed')                       AS closed,
       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM first_agent_reply_at - coalesce(handed_over_at, created_at)))
                FILTER (WHERE first_agent_reply_at IS NOT NULL AND first_agent_reply_at >= coalesce(handed_over_at, created_at)), 0)::float8 AS median_first_reply,
       count(*) FILTER (WHERE first_agent_reply_at IS NOT NULL)        AS replied,
       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM closed_at - created_at))
                FILTER (WHERE closed_at IS NOT NULL), 0)::float8      AS median_close
FROM conversations
WHERE organization_id = sqlc.arg(organization_id)
  AND created_at >= sqlc.arg(from_at) AND created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR channel::text = sqlc.arg(channel)::text);

-- name: ReportDailyVolume :many
SELECT (created_at AT TIME ZONE sqlc.arg(tz)::text)::date AS day, channel, count(*) AS total
FROM conversations
WHERE organization_id = sqlc.arg(organization_id)
  AND created_at >= sqlc.arg(from_at) AND created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR channel::text = sqlc.arg(channel)::text)
GROUP BY 1, 2
ORDER BY 1;

-- name: ReportHandoffReasons :many
SELECT handoff_reason, count(*) AS total
FROM conversations
WHERE organization_id = sqlc.arg(organization_id)
  AND created_at >= sqlc.arg(from_at) AND created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR channel::text = sqlc.arg(channel)::text)
  AND bot_started AND handoff_reason <> ''
GROUP BY 1
ORDER BY 2 DESC;

-- name: ReportCSAT :one
SELECT count(*) AS total,
       coalesce(avg(r.rating), 0)::float8 AS average,
       count(*) FILTER (WHERE r.rating >= 4) AS satisfied,
       count(*) FILTER (WHERE r.rating = 1) AS r1,
       count(*) FILTER (WHERE r.rating = 2) AS r2,
       count(*) FILTER (WHERE r.rating = 3) AS r3,
       count(*) FILTER (WHERE r.rating = 4) AS r4,
       count(*) FILTER (WHERE r.rating = 5) AS r5
FROM csat_responses r
JOIN conversations c ON c.id = r.conversation_id
WHERE r.organization_id = sqlc.arg(organization_id)
  AND r.created_at >= sqlc.arg(from_at) AND r.created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text);

-- name: ReportLowRatings :many
SELECT r.rating, r.created_at, c.id AS conversation_id, c.contact_id,
       coalesce(ct.name, '')::text AS contact_name, coalesce(u.name, '')::text AS agent_name
FROM csat_responses r
JOIN conversations c ON c.id = r.conversation_id
JOIN contacts ct ON ct.id = c.contact_id
LEFT JOIN users u ON u.id = r.agent_id
WHERE r.organization_id = sqlc.arg(organization_id)
  AND r.created_at >= sqlc.arg(from_at) AND r.created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)
  AND r.rating <= 2
ORDER BY r.created_at DESC
LIMIT 10;

-- name: ReportAgents :many
SELECT u.id, u.name, u.role,
       (SELECT count(*) FROM conversations c
        WHERE c.assignee_id = u.id AND c.created_at >= sqlc.arg(from_at) AND c.created_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)) AS conversations,
       (SELECT count(*) FROM conversations c
        WHERE c.assignee_id = u.id AND c.closed_at >= sqlc.arg(from_at) AND c.closed_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)) AS closed,
       (SELECT count(*) FROM messages m JOIN conversations c ON c.id = m.conversation_id
        WHERE m.sender_user_id = u.id AND m.sender = 'agent' AND NOT m.internal
          AND m.created_at >= sqlc.arg(from_at) AND m.created_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)) AS replies,
       coalesce((SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM c.first_agent_reply_at - coalesce(c.handed_over_at, c.created_at)))
        FROM conversations c
        WHERE c.assignee_id = u.id AND c.first_agent_reply_at IS NOT NULL
          AND c.first_agent_reply_at >= coalesce(c.handed_over_at, c.created_at)
          AND c.created_at >= sqlc.arg(from_at) AND c.created_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)), 0)::float8 AS median_first_reply,
       (SELECT count(*) FROM tickets t
        WHERE t.assignee_id = u.id AND t.resolved_at >= sqlc.arg(from_at) AND t.resolved_at < sqlc.arg(to_at)) AS tickets_resolved,
       (SELECT count(*) FROM csat_responses r JOIN conversations c ON c.id = r.conversation_id
        WHERE r.agent_id = u.id AND r.created_at >= sqlc.arg(from_at) AND r.created_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)) AS csat_count,
       coalesce((SELECT avg(r.rating) FROM csat_responses r JOIN conversations c ON c.id = r.conversation_id
        WHERE r.agent_id = u.id AND r.created_at >= sqlc.arg(from_at) AND r.created_at < sqlc.arg(to_at)
          AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)), 0)::float8 AS csat_average
FROM users u
WHERE u.organization_id = sqlc.arg(organization_id) AND u.status = 'active'
ORDER BY u.name;

-- name: ReportTickets :one
SELECT count(*) FILTER (WHERE created_at >= sqlc.arg(from_at) AND created_at < sqlc.arg(to_at)) AS opened,
       count(*) FILTER (WHERE resolved_at >= sqlc.arg(from_at) AND resolved_at < sqlc.arg(to_at)) AS resolved,
       -- Targets that came due in the period (or were met in it).
       count(*) FILTER (WHERE first_response_due_at >= sqlc.arg(from_at) AND first_response_due_at < sqlc.arg(to_at)
                          AND (first_responded_at IS NOT NULL OR first_response_due_at <= now())) AS first_due,
       count(*) FILTER (WHERE first_response_due_at >= sqlc.arg(from_at) AND first_response_due_at < sqlc.arg(to_at)
                          AND first_responded_at IS NOT NULL AND first_responded_at <= first_response_due_at) AS first_met,
       count(*) FILTER (WHERE resolution_due_at >= sqlc.arg(from_at) AND resolution_due_at < sqlc.arg(to_at)
                          AND (resolved_at IS NOT NULL OR resolution_due_at <= now())) AS solve_due,
       count(*) FILTER (WHERE resolution_due_at >= sqlc.arg(from_at) AND resolution_due_at < sqlc.arg(to_at)
                          AND resolved_at IS NOT NULL AND resolution_breached_at IS NULL) AS solve_met,
       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM resolved_at - created_at))
                FILTER (WHERE resolved_at >= sqlc.arg(from_at) AND resolved_at < sqlc.arg(to_at)), 0)::float8 AS median_resolve
FROM tickets
WHERE organization_id = sqlc.arg(organization_id);

-- name: ReportTicketCategories :many
SELECT coalesce(c.name, '')::text AS category, count(*) AS total
FROM tickets t
LEFT JOIN ticket_categories c ON c.id = t.category_id
WHERE t.organization_id = sqlc.arg(organization_id)
  AND t.created_at >= sqlc.arg(from_at) AND t.created_at < sqlc.arg(to_at)
GROUP BY 1
ORDER BY 2 DESC;

-- name: ExportConversations :many
SELECT c.id, c.created_at, c.channel, c.status, c.closed_at, c.bot_started, c.handoff_reason,
       c.handed_over_at, c.first_agent_reply_at,
       coalesce(ct.name, '')::text AS contact_name,
       coalesce(u.name, '')::text  AS assignee_name,
       coalesce(t.name, '')::text  AS team_name,
       coalesce((SELECT r.rating FROM csat_responses r WHERE r.conversation_id = c.id), 0)::int AS rating
FROM conversations c
JOIN contacts ct ON ct.id = c.contact_id
LEFT JOIN users u ON u.id = c.assignee_id
LEFT JOIN teams t ON t.id = c.team_id
WHERE c.organization_id = sqlc.arg(organization_id)
  AND c.created_at >= sqlc.arg(from_at) AND c.created_at < sqlc.arg(to_at)
  AND (sqlc.arg(channel)::text = '' OR c.channel::text = sqlc.arg(channel)::text)
ORDER BY c.created_at
LIMIT 100000;

-- name: ExportTickets :many
SELECT t.number, t.created_at, t.subject, t.status, t.priority,
       coalesce(c.name, '')::text  AS category,
       coalesce(tm.name, '')::text AS team_name,
       coalesce(u.name, '')::text  AS assignee_name,
       t.first_response_due_at, t.first_responded_at, t.first_response_breached_at,
       t.resolution_due_at, t.resolved_at, t.resolution_breached_at, t.closed_at
FROM tickets t
LEFT JOIN ticket_categories c ON c.id = t.category_id
LEFT JOIN teams tm ON tm.id = t.team_id
LEFT JOIN users u ON u.id = t.assignee_id
WHERE t.organization_id = sqlc.arg(organization_id)
  AND t.created_at >= sqlc.arg(from_at) AND t.created_at < sqlc.arg(to_at)
ORDER BY t.number
LIMIT 100000;
