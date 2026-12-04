-- name: CreateAuditLog :exec
INSERT INTO audit_logs (organization_id, actor_user_id, action, target_type, target_id, ip, user_agent, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListAuditLogs :many
-- Newest first. Pass before_id = 0 for the first page.
SELECT a.id, a.action, a.target_type, a.target_id, a.ip, a.metadata, a.created_at,
       coalesce(actor.name, '')::text  AS actor_name,
       coalesce(actor.email, '')::text AS actor_email,
       coalesce(target.name, '')::text AS target_user_name
FROM audit_logs a
LEFT JOIN users actor ON actor.id = a.actor_user_id
LEFT JOIN users target ON a.target_type = 'user' AND target.id::text = a.target_id
WHERE a.organization_id = sqlc.arg(organization_id)
  AND (sqlc.arg(before_id)::bigint = 0 OR a.id < sqlc.arg(before_id)::bigint)
ORDER BY a.id DESC
LIMIT sqlc.arg(page_size);
