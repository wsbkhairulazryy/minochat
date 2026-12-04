-- name: CreateOrganization :one
INSERT INTO organizations (name, slug, timezone)
VALUES ($1, $2, $3)
RETURNING *;

-- name: GetOrganization :one
SELECT * FROM organizations
WHERE id = $1;

-- name: GetOrganizationBySlug :one
SELECT * FROM organizations
WHERE slug = $1;

-- name: UpdateOrganizationSettings :one
UPDATE organizations
SET name = $2, timezone = $3, business_days = $4,
    business_open_minute = $5, business_close_minute = $6
WHERE id = $1
RETURNING *;
