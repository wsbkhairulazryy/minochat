-- +goose Up

-- The people who write to the company. One contact can reach us on several
-- channels; each way of recognising them is a contact_identity.
CREATE TABLE contacts (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name            text        NOT NULL DEFAULT '',
    email           citext,
    phone           text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    last_seen_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX contacts_org_seen_idx ON contacts (organization_id, last_seen_at DESC);

CREATE TRIGGER contacts_set_updated_at
    BEFORE UPDATE ON contacts
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TYPE channel_type AS ENUM ('webchat', 'whatsapp');

-- external_id is the SHA-256 of the widget's visitor token for web chat, and
-- the phone number for WhatsApp (Phase 3).
CREATE TABLE contact_identities (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid         NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    contact_id      uuid         NOT NULL REFERENCES contacts (id) ON DELETE CASCADE,
    channel         channel_type NOT NULL,
    external_id     text         NOT NULL,
    created_at      timestamptz  NOT NULL DEFAULT now(),
    UNIQUE (organization_id, channel, external_id)
);
CREATE INDEX contact_identities_contact_idx ON contact_identities (contact_id);

CREATE TYPE conversation_status AS ENUM ('open', 'closed');

CREATE TABLE conversations (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id      uuid                NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    contact_id           uuid                NOT NULL REFERENCES contacts (id) ON DELETE CASCADE,
    channel              channel_type        NOT NULL,
    status               conversation_status NOT NULL DEFAULT 'open',
    assignee_id          uuid                REFERENCES users (id) ON DELETE SET NULL,
    -- Set while the customer is waiting for a reply; cleared when an agent replies.
    waiting_since        timestamptz,
    last_message_at      timestamptz         NOT NULL DEFAULT now(),
    last_message_preview text                NOT NULL DEFAULT '',
    last_auto_reply_at   timestamptz,
    closed_at            timestamptz,
    created_at           timestamptz         NOT NULL DEFAULT now(),
    updated_at           timestamptz         NOT NULL DEFAULT now()
);
CREATE INDEX conversations_inbox_idx ON conversations (organization_id, status, last_message_at DESC);
CREATE INDEX conversations_contact_idx ON conversations (contact_id, created_at DESC);
CREATE INDEX conversations_assignee_idx ON conversations (assignee_id) WHERE status = 'open';

CREATE TRIGGER conversations_set_updated_at
    BEFORE UPDATE ON conversations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 'system' messages are automatic, such as the out-of-hours reply.
CREATE TYPE message_sender AS ENUM ('contact', 'agent', 'system');

CREATE TABLE messages (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid           NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    conversation_id uuid           NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    sender          message_sender NOT NULL,
    sender_user_id  uuid           REFERENCES users (id) ON DELETE SET NULL,
    body            text           NOT NULL,
    created_at      timestamptz    NOT NULL DEFAULT now()
);
CREATE INDEX messages_conversation_idx ON messages (conversation_id, id);

-- Website chat widget settings.
ALTER TABLE organizations
    ADD COLUMN widget_welcome         text   NOT NULL DEFAULT 'Hi there! How can we help you today?',
    -- Websites allowed to show the widget, like https://www.example.com.
    -- Empty allows any website (for development).
    ADD COLUMN widget_allowed_origins text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE organizations
    DROP COLUMN widget_allowed_origins,
    DROP COLUMN widget_welcome;
DROP TABLE messages;
DROP TYPE message_sender;
DROP TABLE conversations;
DROP TYPE conversation_status;
DROP TABLE contact_identities;
DROP TYPE channel_type;
DROP TABLE contacts;
