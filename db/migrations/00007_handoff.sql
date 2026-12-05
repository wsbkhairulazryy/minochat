-- +goose Up

-- Teams handle groups of topics (Sales, Billing, Technical support). The
-- description says what customers ask the team about; the AI assistant uses
-- it to route new conversations.
CREATE TABLE teams (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name            text        NOT NULL,
    description     text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (organization_id, name)
);

CREATE TRIGGER teams_set_updated_at
    BEFORE UPDATE ON teams
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE team_members (
    team_id uuid NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    PRIMARY KEY (team_id, user_id)
);
CREATE INDEX team_members_user_idx ON team_members (user_id);

-- Whether someone takes new chats. They also count as online only while
-- MinoChat is open in their browser (last_active_at is refreshed by the
-- live-update stream).
CREATE TYPE user_availability AS ENUM ('available', 'away');

ALTER TABLE users
    ADD COLUMN availability     user_availability NOT NULL DEFAULT 'available',
    ADD COLUMN last_active_at   timestamptz,
    ADD COLUMN last_assigned_at timestamptz;

-- team_id: the queue the conversation waits in (NULL is the general queue).
-- routed_at: when the assistant last chose its queue; until then it isn't handed out.
-- summary: the latest AI summary, for whoever picks the conversation up.
ALTER TABLE conversations
    ADD COLUMN team_id    uuid REFERENCES teams (id) ON DELETE SET NULL,
    ADD COLUMN routed_at  timestamptz,
    ADD COLUMN summary    text NOT NULL DEFAULT '',
    ADD COLUMN summary_at timestamptz;
-- Conversations already open are in the general queue.
UPDATE conversations SET routed_at = now() WHERE status = 'open';
CREATE INDEX conversations_waiting_idx ON conversations (organization_id, waiting_since)
    WHERE status = 'open' AND assignee_id IS NULL;

ALTER TABLE organizations
    -- Give waiting conversations to available agents automatically.
    ADD COLUMN auto_assign         boolean NOT NULL DEFAULT true,
    -- An agent gets no more automatic conversations while they have this many open.
    ADD COLUMN max_chats_per_agent integer NOT NULL DEFAULT 5 CHECK (max_chats_per_agent BETWEEN 1 AND 50);

-- Saved replies agents insert with a /shortcut. {name}, {agent} and
-- {company} are filled in when inserted.
CREATE TABLE saved_replies (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    shortcut        text        NOT NULL,
    body            text        NOT NULL,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (organization_id, shortcut)
);

CREATE TRIGGER saved_replies_set_updated_at
    BEFORE UPDATE ON saved_replies
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- +goose Down
DROP TABLE saved_replies;
ALTER TABLE organizations DROP COLUMN max_chats_per_agent, DROP COLUMN auto_assign;
DROP INDEX conversations_waiting_idx;
ALTER TABLE conversations
    DROP COLUMN summary_at,
    DROP COLUMN summary,
    DROP COLUMN routed_at,
    DROP COLUMN team_id;
ALTER TABLE users
    DROP COLUMN last_assigned_at,
    DROP COLUMN last_active_at,
    DROP COLUMN availability;
DROP TYPE user_availability;
DROP TABLE team_members;
DROP TABLE teams;
