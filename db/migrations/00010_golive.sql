-- +goose Up

-- Privacy (PDPA): how long conversations are kept, and the company's
-- privacy notice shown in the website chat.
ALTER TABLE organizations
    -- 0 keeps everything until someone deletes it.
    ADD COLUMN retention_days integer NOT NULL DEFAULT 0 CHECK (retention_days = 0 OR retention_days >= 30),
    ADD COLUMN privacy_url    text    NOT NULL DEFAULT '';

-- Database backups, recorded by the backup job so the app can show the last
-- one and warn when backups stop.
CREATE TABLE backup_runs (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    finished_at timestamptz NOT NULL DEFAULT now(),
    ok          boolean     NOT NULL,
    size_bytes  bigint      NOT NULL DEFAULT 0,
    file        text        NOT NULL DEFAULT '',
    note        text        NOT NULL DEFAULT ''
);

-- When admins were last warned about something wrong with the system, so a
-- problem is reported once a day rather than every minute.
CREATE TABLE system_alerts (
    kind        text PRIMARY KEY,
    alerted_at  timestamptz NOT NULL
);

-- +goose Down
DROP TABLE system_alerts;
DROP TABLE backup_runs;
ALTER TABLE organizations DROP COLUMN privacy_url, DROP COLUMN retention_days;
