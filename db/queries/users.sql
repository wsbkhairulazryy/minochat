-- name: CreateUser :one
INSERT INTO users (organization_id, email, name, password_hash, role)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetUserByID :one
SELECT * FROM users
WHERE id = $1;

-- name: GetUserByEmail :one
SELECT * FROM users
WHERE email = $1;

-- name: GetUserInOrganization :one
SELECT * FROM users
WHERE id = $1 AND organization_id = $2;

-- name: ListUsersByOrganization :many
SELECT * FROM users
WHERE organization_id = $1
ORDER BY status, name;

-- name: CountUsers :one
SELECT count(*) FROM users;

-- name: CountActiveAdmins :one
SELECT count(*) FROM users
WHERE organization_id = $1 AND role = 'admin' AND status = 'active';

-- name: UpdateUserProfile :one
UPDATE users SET name = $2, role = $3
WHERE id = $1
RETURNING *;

-- name: UpdateUserName :exec
UPDATE users SET name = $2
WHERE id = $1;

-- name: SetUserPassword :exec
-- Also ends every existing session for the user.
UPDATE users SET password_hash = $2, auth_version = auth_version + 1
WHERE id = $1;

-- name: RehashUserPassword :exec
-- Same password, stronger hash settings: sessions stay valid.
UPDATE users SET password_hash = $2
WHERE id = $1;

-- name: SetUserStatus :exec
UPDATE users SET status = $2, auth_version = auth_version + 1
WHERE id = $1;

-- name: TouchUserLogin :exec
UPDATE users SET last_login_at = now()
WHERE id = $1;

-- name: EnableUserTOTP :exec
UPDATE users SET totp_secret_enc = $2, totp_enabled_at = now(), totp_last_step = $3
WHERE id = $1;

-- name: DisableUserTOTP :exec
UPDATE users SET totp_secret_enc = NULL, totp_enabled_at = NULL, totp_last_step = 0,
    auth_version = auth_version + 1
WHERE id = $1;

-- name: AdvanceUserTOTPStep :execrows
-- Succeeds only if the step is newer than the last one used.
UPDATE users SET totp_last_step = sqlc.arg(step)
WHERE id = sqlc.arg(id) AND totp_last_step < sqlc.arg(step);
