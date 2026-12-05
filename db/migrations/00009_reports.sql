-- +goose Up

-- Facts reports need, recorded as things happen.
-- bot_started: the AI assistant answered the conversation first.
-- handed_over_at: when it passed to a person (handover or take over).
-- first_agent_reply_at: the first reply from a person.
-- csat_requested_at: when the satisfaction question was sent.
ALTER TABLE conversations
    ADD COLUMN bot_started          boolean NOT NULL DEFAULT false,
    ADD COLUMN handed_over_at       timestamptz,
    ADD COLUMN first_agent_reply_at timestamptz,
    ADD COLUMN csat_requested_at    timestamptz;

UPDATE conversations c SET
    bot_started = EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = c.id AND m.sender = 'bot'),
    first_agent_reply_at = (SELECT min(m.created_at) FROM messages m
                            WHERE m.conversation_id = c.id AND m.sender = 'agent' AND NOT m.internal),
    handed_over_at = (SELECT min(m.created_at) FROM messages m
                      WHERE m.conversation_id = c.id AND m.internal AND m.sender = 'system'
                        AND (m.body LIKE 'Handed over to the team%' OR m.body LIKE '% took over from the assistant.'));

CREATE INDEX conversations_org_created_idx ON conversations (organization_id, created_at);

-- Customer satisfaction: one rating (1 to 5) per conversation.
CREATE TABLE csat_responses (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    conversation_id uuid        NOT NULL UNIQUE REFERENCES conversations (id) ON DELETE CASCADE,
    agent_id        uuid REFERENCES users (id) ON DELETE SET NULL,
    rating          smallint    NOT NULL CHECK (rating BETWEEN 1 AND 5),
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX csat_responses_org_created_idx ON csat_responses (organization_id, created_at);

ALTER TABLE organizations ADD COLUMN csat_enabled boolean NOT NULL DEFAULT true;

-- +goose Down
ALTER TABLE organizations DROP COLUMN csat_enabled;
DROP TABLE csat_responses;
DROP INDEX conversations_org_created_idx;
ALTER TABLE conversations
    DROP COLUMN csat_requested_at,
    DROP COLUMN first_agent_reply_at,
    DROP COLUMN handed_over_at,
    DROP COLUMN bot_started;
