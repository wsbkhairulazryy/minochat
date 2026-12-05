-- +goose Up

CREATE TYPE ticket_status AS ENUM ('open', 'pending', 'resolved', 'closed');
CREATE TYPE ticket_priority AS ENUM ('low', 'normal', 'high', 'urgent');

CREATE TABLE ticket_categories (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name            text        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (organization_id, name)
);

-- Targets in business minutes (counted only during business hours).
-- A missing row means the built-in default for that priority.
CREATE TABLE sla_policies (
    organization_id        uuid            NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    priority               ticket_priority NOT NULL,
    first_response_minutes integer         NOT NULL CHECK (first_response_minutes > 0),
    resolution_minutes     integer         NOT NULL CHECK (resolution_minutes > 0),
    PRIMARY KEY (organization_id, priority)
);

-- Ticket numbers count up per company from 1001.
ALTER TABLE organizations ADD COLUMN ticket_seq bigint NOT NULL DEFAULT 1000;

CREATE TABLE tickets (
    id                         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id            uuid            NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    number                     bigint          NOT NULL,
    subject                    text            NOT NULL,
    description                text            NOT NULL DEFAULT '',
    status                     ticket_status   NOT NULL DEFAULT 'open',
    priority                   ticket_priority NOT NULL DEFAULT 'normal',
    category_id                uuid REFERENCES ticket_categories (id) ON DELETE SET NULL,
    team_id                    uuid REFERENCES teams (id) ON DELETE SET NULL,
    assignee_id                uuid REFERENCES users (id) ON DELETE SET NULL,
    contact_id                 uuid REFERENCES contacts (id) ON DELETE SET NULL,
    conversation_id            uuid REFERENCES conversations (id) ON DELETE SET NULL,
    created_by                 uuid REFERENCES users (id) ON DELETE SET NULL,
    -- SLA. Due times move later while the ticket waits on the customer.
    first_response_due_at      timestamptz,
    resolution_due_at          timestamptz,
    first_responded_at         timestamptz,
    sla_warned_at              timestamptz,
    first_response_breached_at timestamptz,
    resolution_breached_at     timestamptz,
    pending_since              timestamptz,
    resolved_at                timestamptz,
    closed_at                  timestamptz,
    created_at                 timestamptz     NOT NULL DEFAULT now(),
    updated_at                 timestamptz     NOT NULL DEFAULT now(),
    UNIQUE (organization_id, number)
);
CREATE INDEX tickets_org_status_idx ON tickets (organization_id, status, created_at DESC);
CREATE INDEX tickets_assignee_idx ON tickets (assignee_id) WHERE status IN ('open', 'pending');
CREATE INDEX tickets_contact_idx ON tickets (contact_id);
CREATE INDEX tickets_conversation_idx ON tickets (conversation_id);

CREATE TRIGGER tickets_set_updated_at
    BEFORE UPDATE ON tickets
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- The ticket's history: comments (internal) and every change.
CREATE TYPE ticket_event_kind AS ENUM ('created', 'comment', 'change', 'sla', 'customer');

CREATE TABLE ticket_events (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid              NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    ticket_id       uuid              NOT NULL REFERENCES tickets (id) ON DELETE CASCADE,
    kind            ticket_event_kind NOT NULL,
    author_id       uuid REFERENCES users (id) ON DELETE SET NULL,
    body            text              NOT NULL,
    created_at      timestamptz       NOT NULL DEFAULT now()
);
CREATE INDEX ticket_events_ticket_idx ON ticket_events (ticket_id, id);

-- In-app notifications (the bell). Some are emailed too.
CREATE TABLE notifications (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    body            text        NOT NULL,
    url             text        NOT NULL,
    read_at         timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notifications_user_idx ON notifications (user_id, created_at DESC);

-- +goose Down
DROP TABLE notifications;
DROP TABLE ticket_events;
DROP TYPE ticket_event_kind;
DROP TABLE tickets;
ALTER TABLE organizations DROP COLUMN ticket_seq;
DROP TABLE sla_policies;
DROP TABLE ticket_categories;
DROP TYPE ticket_priority;
DROP TYPE ticket_status;
