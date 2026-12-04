-- +goose Up

-- Invited users have no password until they accept the invite.
ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;

ALTER TABLE users
    -- Bumped whenever existing sessions must stop working
    -- (password change, account disabled, 2FA reset).
    ADD COLUMN auth_version    integer     NOT NULL DEFAULT 1,
    -- Authenticator-app secret, encrypted with APP_SECRET_KEY.
    ADD COLUMN totp_secret_enc bytea,
    ADD COLUMN totp_enabled_at timestamptz,
    -- Last 30-second step accepted, so a code can't be used twice.
    ADD COLUMN totp_last_step  bigint      NOT NULL DEFAULT 0;

-- Login sessions (format required by github.com/alexedwards/scs/pgxstore).
CREATE TABLE sessions (
    token  text PRIMARY KEY,
    data   bytea       NOT NULL,
    expiry timestamptz NOT NULL
);
CREATE INDEX sessions_expiry_idx ON sessions (expiry);

-- One-time links for password resets and invitations. Only a hash of the
-- token is stored, so a database leak doesn't expose working links.
CREATE TYPE password_token_purpose AS ENUM ('reset', 'invite');

CREATE TABLE password_tokens (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid                   NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash bytea                  NOT NULL UNIQUE,
    purpose    password_token_purpose NOT NULL,
    expires_at timestamptz            NOT NULL,
    used_at    timestamptz,
    created_at timestamptz            NOT NULL DEFAULT now()
);
CREATE INDEX password_tokens_user_id_idx ON password_tokens (user_id);

-- Single-use codes for logging in without the authenticator app.
CREATE TABLE recovery_codes (
    id        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id   uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash bytea       NOT NULL,
    used_at   timestamptz
);
CREATE INDEX recovery_codes_user_id_idx ON recovery_codes (user_id);

-- Who did what, and when. Rows are never updated or deleted by the app.
CREATE TABLE audit_logs (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    actor_user_id   uuid        REFERENCES users (id) ON DELETE SET NULL,
    action          text        NOT NULL,
    target_type     text        NOT NULL DEFAULT '',
    target_id       text        NOT NULL DEFAULT '',
    ip              text        NOT NULL DEFAULT '',
    user_agent      text        NOT NULL DEFAULT '',
    metadata        jsonb       NOT NULL DEFAULT '{}',
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_logs_org_id_idx ON audit_logs (organization_id, id DESC);

-- +goose Down
DROP TABLE audit_logs;
DROP TABLE recovery_codes;
DROP TABLE password_tokens;
DROP TYPE password_token_purpose;
DROP TABLE sessions;
ALTER TABLE users
    DROP COLUMN totp_last_step,
    DROP COLUMN totp_enabled_at,
    DROP COLUMN totp_secret_enc,
    DROP COLUMN auth_version;
-- Invited users without a password would break the old NOT NULL rule.
DELETE FROM users WHERE password_hash IS NULL;
ALTER TABLE users ALTER COLUMN password_hash SET NOT NULL;
