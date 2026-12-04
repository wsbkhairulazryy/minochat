-- +goose Up

-- Knowledge the AI assistant answers from. Each document is split into
-- chunks; each chunk has an embedding (Gemini, 768 dimensions) for search.
CREATE TYPE kb_source AS ENUM ('faq', 'text', 'pdf', 'docx');
CREATE TYPE kb_status AS ENUM ('processing', 'ready', 'failed');

CREATE TABLE kb_documents (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    title           text        NOT NULL,
    source          kb_source   NOT NULL,
    filename        text        NOT NULL DEFAULT '',
    content         text        NOT NULL,
    status          kb_status   NOT NULL DEFAULT 'processing',
    error           text        NOT NULL DEFAULT '',
    chunk_count     integer     NOT NULL DEFAULT 0,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX kb_documents_org_idx ON kb_documents (organization_id, created_at DESC);

CREATE TRIGGER kb_documents_set_updated_at
    BEFORE UPDATE ON kb_documents
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE kb_chunks (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid         NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    document_id     uuid         NOT NULL REFERENCES kb_documents (id) ON DELETE CASCADE,
    ordinal         integer      NOT NULL,
    content         text         NOT NULL,
    embedding       vector(768)  NOT NULL
);
CREATE INDEX kb_chunks_document_idx ON kb_chunks (document_id);
CREATE INDEX kb_chunks_embedding_idx ON kb_chunks USING hnsw (embedding vector_cosine_ops);

-- The assistant's settings.
ALTER TABLE organizations
    ADD COLUMN ai_webchat      boolean NOT NULL DEFAULT false,
    ADD COLUMN ai_whatsapp     boolean NOT NULL DEFAULT false,
    ADD COLUMN ai_name         text    NOT NULL DEFAULT 'Mino',
    ADD COLUMN ai_instructions text    NOT NULL DEFAULT '';

-- bot_active: the assistant answers this conversation until it hands over
-- to a person (or an agent takes over).
ALTER TABLE conversations
    ADD COLUMN bot_active     boolean NOT NULL DEFAULT false,
    ADD COLUMN handoff_reason text    NOT NULL DEFAULT '';

ALTER TYPE message_sender ADD VALUE IF NOT EXISTS 'bot';

ALTER TABLE messages
    -- Internal notes are for agents only: never shown to or sent to customers.
    ADD COLUMN internal   boolean NOT NULL DEFAULT false,
    -- The knowledge-base documents a bot answer was based on.
    ADD COLUMN ai_sources jsonb   NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE messages DROP COLUMN ai_sources, DROP COLUMN internal;
-- Enum values can't be dropped; bot messages become system messages.
UPDATE messages SET sender = 'system' WHERE sender::text = 'bot';
ALTER TABLE conversations DROP COLUMN handoff_reason, DROP COLUMN bot_active;
ALTER TABLE organizations
    DROP COLUMN ai_instructions,
    DROP COLUMN ai_name,
    DROP COLUMN ai_whatsapp,
    DROP COLUMN ai_webchat;
DROP TABLE kb_chunks;
DROP TABLE kb_documents;
DROP TYPE kb_status;
DROP TYPE kb_source;
