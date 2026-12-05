-- +goose Up

-- Labels: free-text tags on customers ("vip") and conversations ("refund"),
-- set by agents or automation rules.
ALTER TABLE contacts      ADD COLUMN labels text[] NOT NULL DEFAULT '{}';
ALTER TABLE conversations ADD COLUMN labels text[] NOT NULL DEFAULT '{}';

-- Automation rules: when <trigger>, if every condition holds, do the actions.
-- conditions: [{"field":"message","op":"contains","value":"refund, pulang duit"}]
-- actions:    [{"type":"set_team","value":"<team id>"}]
CREATE TABLE automation_rules (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name            text        NOT NULL,
    enabled         boolean     NOT NULL DEFAULT true,
    trigger         text        NOT NULL,
    -- For timed triggers: minutes waiting, or hours without a reply.
    trigger_after   integer     NOT NULL DEFAULT 0,
    conditions      jsonb       NOT NULL DEFAULT '[]',
    actions         jsonb       NOT NULL DEFAULT '[]',
    position        integer     NOT NULL DEFAULT 0,
    run_count       bigint      NOT NULL DEFAULT 0,
    last_run_at     timestamptz,
    created_by      uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX automation_rules_org_trigger_idx ON automation_rules (organization_id, trigger) WHERE enabled;

CREATE TRIGGER automation_rules_set_updated_at
    BEFORE UPDATE ON automation_rules
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Every time a rule ran (or failed), for the activity log and so a rule
-- runs at most once per conversation.
CREATE TABLE automation_runs (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id uuid        NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    rule_id         uuid        NOT NULL REFERENCES automation_rules (id) ON DELETE CASCADE,
    conversation_id uuid REFERENCES conversations (id) ON DELETE SET NULL,
    ticket_id       uuid REFERENCES tickets (id) ON DELETE SET NULL,
    ok              boolean     NOT NULL,
    detail          text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX automation_runs_rule_conv_idx ON automation_runs (rule_id, conversation_id);
CREATE INDEX automation_runs_org_idx ON automation_runs (organization_id, created_at DESC);

-- +goose Down
DROP TABLE automation_runs;
DROP TABLE automation_rules;
ALTER TABLE conversations DROP COLUMN labels;
ALTER TABLE contacts DROP COLUMN labels;
