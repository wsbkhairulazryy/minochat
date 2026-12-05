-- +goose Up

-- Automation webhooks are signed with this company secret (HMAC-SHA256).
ALTER TABLE organizations ADD COLUMN webhook_secret text NOT NULL
    DEFAULT replace(gen_random_uuid()::text, '-', '') || replace(gen_random_uuid()::text, '-', '');

-- Guided chat flows: menus and questions the customer answers before (or
-- instead of) the AI assistant. steps holds the steps as JSON.
CREATE TABLE chat_flows (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name            text        NOT NULL,
    enabled         boolean     NOT NULL DEFAULT false,
    -- 'new': every new conversation; 'keyword': when the customer sends one of keywords.
    trigger         text        NOT NULL DEFAULT 'new',
    keywords        text[]      NOT NULL DEFAULT '{}',
    -- '' for every channel, or 'webchat' / 'whatsapp'.
    channel         text        NOT NULL DEFAULT '',
    steps           jsonb       NOT NULL DEFAULT '[]',
    position        integer     NOT NULL DEFAULT 0,
    started_count   bigint      NOT NULL DEFAULT 0,
    finished_count  bigint      NOT NULL DEFAULT 0,
    handover_count  bigint      NOT NULL DEFAULT 0,
    created_by      uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX chat_flows_org_idx ON chat_flows (organization_id, position);
CREATE TRIGGER chat_flows_set_updated_at
    BEFORE UPDATE ON chat_flows
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Where a conversation is in a flow.
ALTER TABLE conversations
    ADD COLUMN flow_id    uuid REFERENCES chat_flows (id) ON DELETE SET NULL,
    ADD COLUMN flow_step  text        NOT NULL DEFAULT '',
    ADD COLUMN flow_vars  jsonb       NOT NULL DEFAULT '{}',
    ADD COLUMN flow_tries integer     NOT NULL DEFAULT 0,
    ADD COLUMN flow_at    timestamptz;

-- Choices offered with a message (shown as buttons).
ALTER TABLE messages ADD COLUMN options text[] NOT NULL DEFAULT '{}';

-- Ticket processes: stages a ticket of a category goes through, with
-- checklists, approvals and targets. stages holds them as JSON.
CREATE TABLE ticket_processes (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    category_id     uuid        NOT NULL UNIQUE REFERENCES ticket_categories (id) ON DELETE CASCADE,
    name            text        NOT NULL,
    stages          jsonb       NOT NULL DEFAULT '[]',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER ticket_processes_set_updated_at
    BEFORE UPDATE ON ticket_processes
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- A ticket keeps a copy of its process, so changing the process later
-- doesn't disturb tickets already on their way.
ALTER TABLE tickets
    ADD COLUMN process            jsonb,
    ADD COLUMN stage              integer     NOT NULL DEFAULT 0,
    ADD COLUMN stage_started_at   timestamptz,
    ADD COLUMN stage_due_at       timestamptz,
    ADD COLUMN stage_warned_at    timestamptz,
    ADD COLUMN checklist_done     text[]      NOT NULL DEFAULT '{}',
    -- '' (none), 'pending' or 'rejected'
    ADD COLUMN approval           text        NOT NULL DEFAULT '',
    ADD COLUMN approval_by        uuid REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN approval_at        timestamptz;
CREATE INDEX tickets_approval_idx ON tickets (organization_id) WHERE approval = 'pending';

-- +goose Down
DROP INDEX tickets_approval_idx;
ALTER TABLE tickets
    DROP COLUMN process, DROP COLUMN stage, DROP COLUMN stage_started_at, DROP COLUMN stage_due_at,
    DROP COLUMN stage_warned_at, DROP COLUMN checklist_done, DROP COLUMN approval,
    DROP COLUMN approval_by, DROP COLUMN approval_at;
DROP TABLE ticket_processes;
ALTER TABLE messages DROP COLUMN options;
ALTER TABLE conversations
    DROP COLUMN flow_id, DROP COLUMN flow_step, DROP COLUMN flow_vars, DROP COLUMN flow_tries, DROP COLUMN flow_at;
DROP TABLE chat_flows;
ALTER TABLE organizations DROP COLUMN webhook_secret;
