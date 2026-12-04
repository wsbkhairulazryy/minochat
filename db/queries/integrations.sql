-- name: CreateIntegration :one
INSERT INTO integrations (organization_id, kind, name, config, secrets_enc)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetIntegration :one
SELECT * FROM integrations
WHERE id = $1 AND organization_id = $2;

-- name: GetIntegrationByID :one
-- For webhooks, which arrive without a logged-in user.
SELECT * FROM integrations
WHERE id = $1;

-- name: ListIntegrations :many
SELECT * FROM integrations
WHERE organization_id = $1
ORDER BY kind, created_at;

-- name: UpdateIntegration :one
UPDATE integrations SET name = $2, config = $3, secrets_enc = $4
WHERE id = $1
RETURNING *;

-- name: SetIntegrationStatus :exec
UPDATE integrations
SET status = $2, last_error = $3, last_checked_at = now()
WHERE id = $1;

-- name: FindWhatsAppIntegrationsByPhoneID :many
SELECT * FROM integrations
WHERE kind = 'whatsapp' AND config->>'phone_number_id' = $1::text;
