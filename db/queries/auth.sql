-- name: CreatePasswordToken :one
INSERT INTO password_tokens (user_id, token_hash, purpose, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetUsablePasswordToken :one
SELECT * FROM password_tokens
WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now();

-- name: UsePasswordToken :execrows
UPDATE password_tokens SET used_at = now()
WHERE id = $1 AND used_at IS NULL;

-- name: RevokePasswordTokens :exec
-- Invalidates every unused link for a user.
UPDATE password_tokens SET used_at = now()
WHERE user_id = $1 AND used_at IS NULL;

-- name: CreateRecoveryCode :exec
INSERT INTO recovery_codes (user_id, code_hash)
VALUES ($1, $2);

-- name: DeleteRecoveryCodes :exec
DELETE FROM recovery_codes
WHERE user_id = $1;

-- name: UseRecoveryCode :execrows
UPDATE recovery_codes SET used_at = now()
WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL;

-- name: CountUnusedRecoveryCodes :one
SELECT count(*) FROM recovery_codes
WHERE user_id = $1 AND used_at IS NULL;
