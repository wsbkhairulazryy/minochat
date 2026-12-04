-- +goose Up

-- Business hours, used from Phase 2 for routing and out-of-hours replies.
-- Days are ISO weekdays (1 = Monday ... 7 = Sunday); times are minutes
-- after midnight in the organization's time zone.
ALTER TABLE organizations
    ADD COLUMN business_days         smallint[] NOT NULL DEFAULT '{1,2,3,4,5}',
    ADD COLUMN business_open_minute  integer    NOT NULL DEFAULT 600,  -- 10:00
    ADD COLUMN business_close_minute integer    NOT NULL DEFAULT 1020, -- 17:00
    ADD CONSTRAINT business_hours_valid CHECK (
        business_open_minute BETWEEN 0 AND 1439
        AND business_close_minute BETWEEN 1 AND 1440
        AND business_open_minute < business_close_minute
    );

-- One row per logged-in browser, so people can see where they're logged in
-- and log out other devices. The cookie session (table "sessions") points
-- at a row here; a row stops counting once revoked, expired, or when the
-- user's auth_version moves on.
CREATE TABLE user_sessions (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    auth_version integer     NOT NULL,
    ip           text        NOT NULL DEFAULT '',
    user_agent   text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz
);
CREATE INDEX user_sessions_user_id_idx ON user_sessions (user_id);

-- +goose Down
DROP TABLE user_sessions;
ALTER TABLE organizations
    DROP CONSTRAINT business_hours_valid,
    DROP COLUMN business_close_minute,
    DROP COLUMN business_open_minute,
    DROP COLUMN business_days;
