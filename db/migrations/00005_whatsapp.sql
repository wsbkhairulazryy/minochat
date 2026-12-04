-- +goose Up

-- Connections to outside services (WhatsApp now, Gemini in Phase 4).
-- config holds settings that aren't secret; secrets_enc holds a JSON object
-- of secrets encrypted with APP_SECRET_KEY (AES-256-GCM).
CREATE TYPE integration_kind AS ENUM ('whatsapp', 'gemini');
CREATE TYPE integration_status AS ENUM ('active', 'disabled', 'error');

CREATE TABLE integrations (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid               NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    kind            integration_kind   NOT NULL,
    name            text               NOT NULL,
    config          jsonb              NOT NULL DEFAULT '{}',
    secrets_enc     bytea,
    status          integration_status NOT NULL DEFAULT 'active',
    last_checked_at timestamptz,
    last_error      text               NOT NULL DEFAULT '',
    created_at      timestamptz        NOT NULL DEFAULT now(),
    updated_at      timestamptz        NOT NULL DEFAULT now()
);
CREATE INDEX integrations_org_kind_idx ON integrations (organization_id, kind);

CREATE TRIGGER integrations_set_updated_at
    BEFORE UPDATE ON integrations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Which WhatsApp number a conversation came in on, and when the customer
-- last wrote (WhatsApp allows free-form replies for 24 hours after that).
ALTER TABLE conversations
    ADD COLUMN integration_id           uuid REFERENCES integrations (id) ON DELETE SET NULL,
    ADD COLUMN last_contact_message_at timestamptz;

CREATE TYPE delivery_status AS ENUM ('pending', 'sent', 'delivered', 'read', 'failed');

ALTER TABLE messages
    -- The channel's own message id (WhatsApp "wamid..."), for status updates
    -- and to ignore webhook retries.
    ADD COLUMN external_id    text,
    ADD COLUMN delivery       delivery_status,
    ADD COLUMN delivery_error text NOT NULL DEFAULT '',
    -- Attachments: kind is image, document, audio, video or sticker.
    ADD COLUMN media_kind     text NOT NULL DEFAULT '',
    ADD COLUMN media_mime     text NOT NULL DEFAULT '',
    ADD COLUMN media_filename text NOT NULL DEFAULT '',
    ADD COLUMN media_key      text NOT NULL DEFAULT '', -- object key in file storage
    ADD COLUMN media_remote   text NOT NULL DEFAULT '', -- the channel's media id, until downloaded
    -- Template messages, for replying after the 24-hour window.
    ADD COLUMN template_name  text NOT NULL DEFAULT '';

CREATE UNIQUE INDEX messages_external_id_idx ON messages (organization_id, external_id)
    WHERE external_id IS NOT NULL;

-- +goose Down
DROP INDEX messages_external_id_idx;
ALTER TABLE messages
    DROP COLUMN template_name,
    DROP COLUMN media_remote,
    DROP COLUMN media_key,
    DROP COLUMN media_filename,
    DROP COLUMN media_mime,
    DROP COLUMN media_kind,
    DROP COLUMN delivery_error,
    DROP COLUMN delivery,
    DROP COLUMN external_id;
DROP TYPE delivery_status;
ALTER TABLE conversations
    DROP COLUMN last_contact_message_at,
    DROP COLUMN integration_id;
DROP TABLE integrations;
DROP TYPE integration_status;
DROP TYPE integration_kind;
