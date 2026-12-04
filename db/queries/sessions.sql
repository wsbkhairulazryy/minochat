-- name: CreateUserSession :one
INSERT INTO user_sessions (user_id, auth_version, ip, user_agent, expires_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetSessionUser :one
-- The user behind a live session, with their organization's settings.
SELECT sqlc.embed(users), sqlc.embed(user_sessions), sqlc.embed(organizations)
FROM user_sessions
JOIN users ON users.id = user_sessions.user_id
JOIN organizations ON organizations.id = users.organization_id
WHERE user_sessions.id = $1
  AND user_sessions.revoked_at IS NULL
  AND user_sessions.expires_at > now()
  AND user_sessions.auth_version = users.auth_version
  AND users.status = 'active';

-- name: TouchUserSession :exec
-- Updates "last active" at most every 5 minutes, to keep writes low.
UPDATE user_sessions SET last_seen_at = now(), ip = $2
WHERE id = $1 AND last_seen_at < now() - interval '5 minutes';

-- name: ListLiveUserSessions :many
SELECT s.* FROM user_sessions s
JOIN users u ON u.id = s.user_id
WHERE s.user_id = $1
  AND s.revoked_at IS NULL
  AND s.expires_at > now()
  AND s.auth_version = u.auth_version
ORDER BY s.last_seen_at DESC;

-- name: RevokeUserSession :execrows
UPDATE user_sessions SET revoked_at = now()
WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL;

-- name: RevokeOtherUserSessions :execrows
UPDATE user_sessions SET revoked_at = now()
WHERE user_id = $1 AND id <> $2 AND revoked_at IS NULL;

-- name: DeleteOldUserSessions :execrows
-- Keeps 30 days of history for the record, then removes rows.
DELETE FROM user_sessions
WHERE expires_at < now() - interval '30 days';
