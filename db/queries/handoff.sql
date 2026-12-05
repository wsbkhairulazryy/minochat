-- ---- teams ------------------------------------------------------------------

-- name: ListTeams :many
SELECT t.*,
       (SELECT count(*) FROM team_members m WHERE m.team_id = t.id) AS member_count
FROM teams t
WHERE t.organization_id = $1
ORDER BY t.name;

-- name: GetTeam :one
SELECT * FROM teams
WHERE id = $1 AND organization_id = $2;

-- name: CreateTeam :one
INSERT INTO teams (organization_id, name, description)
VALUES ($1, $2, $3)
RETURNING *;

-- name: UpdateTeam :one
UPDATE teams SET name = $3, description = $4
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: DeleteTeam :execrows
DELETE FROM teams
WHERE id = $1 AND organization_id = $2;

-- name: ListTeamMemberships :many
-- Everyone in every team of the organization.
SELECT m.team_id, u.id AS user_id, u.name AS user_name
FROM team_members m
JOIN teams t ON t.id = m.team_id
JOIN users u ON u.id = m.user_id
WHERE t.organization_id = $1
ORDER BY u.name;

-- name: ClearTeamMembers :exec
DELETE FROM team_members WHERE team_id = $1;

-- name: AddTeamMember :exec
INSERT INTO team_members (team_id, user_id)
VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: ListUserTeamIDs :many
SELECT team_id FROM team_members WHERE user_id = $1;

-- name: SetConversationTeam :exec
UPDATE conversations SET team_id = sqlc.narg(team_id)
WHERE id = $1;

-- ---- availability -------------------------------------------------------------

-- name: SetUserAvailability :exec
UPDATE users SET availability = $2
WHERE id = $1;

-- name: TouchUserActive :one
-- Called while MinoChat is open in the person's browser. Returns when they
-- were last active before this, to notice them coming online.
UPDATE users u SET last_active_at = now()
FROM (SELECT x.id, x.last_active_at AS previous FROM users x WHERE x.id = $1 FOR UPDATE) p
WHERE u.id = p.id
RETURNING p.previous;

-- name: ListAgentLoad :many
-- Everyone active, with how many open conversations they have.
SELECT u.id, u.name, u.role, u.availability, u.last_active_at,
       (SELECT count(*) FROM conversations c WHERE c.assignee_id = u.id AND c.status = 'open') AS open_count
FROM users u
WHERE u.organization_id = $1 AND u.status = 'active'
ORDER BY u.name;

-- ---- routing -----------------------------------------------------------------

-- name: MarkConversationRouted :exec
UPDATE conversations SET routed_at = now()
WHERE id = $1;

-- name: SetConversationSummary :exec
UPDATE conversations SET summary = $2, summary_at = now()
WHERE id = $1;

-- name: ListWaitingForAgent :many
-- Customers waiting for a person who has nobody yet, longest wait first,
-- once the assistant has chosen their queue. Locked, so two workers don't
-- hand out the same conversation.
SELECT id, team_id FROM conversations
WHERE organization_id = $1 AND status = 'open' AND assignee_id IS NULL
  AND NOT bot_active AND waiting_since IS NOT NULL AND routed_at IS NOT NULL
ORDER BY waiting_since
LIMIT 50
FOR UPDATE SKIP LOCKED;

-- name: PickAgent :one
-- The available, online agent with the fewest open conversations, below the
-- limit. For a team's conversation only its members count (if it has any);
-- ties go to whoever has waited longest for a new one.
SELECT u.id, u.name
FROM users u
WHERE u.organization_id = sqlc.arg(organization_id)
  AND u.status = 'active' AND u.availability = 'available'
  AND u.last_active_at > sqlc.arg(online_since)
  AND (sqlc.narg(team_id)::uuid IS NULL
       OR NOT EXISTS (SELECT 1 FROM team_members m WHERE m.team_id = sqlc.narg(team_id)::uuid)
       OR EXISTS (SELECT 1 FROM team_members m WHERE m.team_id = sqlc.narg(team_id)::uuid AND m.user_id = u.id))
  AND (SELECT count(*) FROM conversations c WHERE c.assignee_id = u.id AND c.status = 'open') < sqlc.arg(max_open)::bigint
ORDER BY (SELECT count(*) FROM conversations c WHERE c.assignee_id = u.id AND c.status = 'open'),
         u.last_assigned_at NULLS FIRST, u.id
LIMIT 1;

-- name: ListAutoAssignOrganizations :many
SELECT id FROM organizations WHERE auto_assign;

-- name: TouchUserAssigned :exec
UPDATE users SET last_assigned_at = now()
WHERE id = $1;

-- name: UpdateRoutingSettings :one
UPDATE organizations SET auto_assign = $2, max_chats_per_agent = $3
WHERE id = $1
RETURNING *;

-- ---- saved replies -----------------------------------------------------------

-- name: ListSavedReplies :many
SELECT * FROM saved_replies
WHERE organization_id = sqlc.arg(organization_id)
  AND (sqlc.arg(search)::text = ''
       OR shortcut ILIKE sqlc.arg(search)::text || '%'
       OR body ILIKE '%' || sqlc.arg(search)::text || '%')
ORDER BY shortcut
LIMIT 200;

-- name: GetSavedReply :one
SELECT * FROM saved_replies
WHERE id = $1 AND organization_id = $2;

-- name: CreateSavedReply :one
INSERT INTO saved_replies (organization_id, shortcut, body, created_by)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: UpdateSavedReply :one
UPDATE saved_replies SET shortcut = $3, body = $4
WHERE id = $1 AND organization_id = $2
RETURNING *;

-- name: DeleteSavedReply :execrows
DELETE FROM saved_replies
WHERE id = $1 AND organization_id = $2;

-- name: HandBackToBot :exec
-- The assistant answers again; the conversation leaves the agent's queue.
UPDATE conversations
SET bot_active = true, handoff_reason = '', assignee_id = NULL, waiting_since = NULL
WHERE id = $1;

-- name: CountContactMessages :one
SELECT count(*) FROM messages
WHERE conversation_id = $1 AND sender = 'contact';
