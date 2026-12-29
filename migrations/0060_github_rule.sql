-- What GitHub activity does to a team's tickets: rules the team edits, not code.
-- docs/adr/0011-github-rules.md is the decision.
--
--
-- github_automation: one row per team that has saved its rules
--
-- mode is the team's switch. 'test' decides everything and moves nothing, writing down what
-- it would have done; it is what a team with no row gets, along with suggested rules worked
-- out from its statuses. version is the precondition token for an edit, which replaces the
-- whole list.
--
--
-- github_rule: "when this happens, and the ticket is there, move it here"
--
-- Statuses are referenced by id, so renaming one changes nothing. Deleting one must not
-- delete the rule or, worse, quietly change what it means:
--
--   * to_status_id becomes null, and the rule has nowhere to move a ticket;
--   * a github_rule_from row goes, and a 'listed' rule left with none matches nothing.
--     It does not turn into "any".
--
-- Either way the rule stops acting and is shown as needing attention.
--
-- trigger has no CHECK, for the reason 0059 gives.
--
--
-- github_event gains what became of it
--
-- The status names are copies, as in 0048: the log must still read after a rename.

-- +migrate Up

CREATE TABLE github_automation (
    team_id    uuid        PRIMARY KEY REFERENCES team(id) ON DELETE CASCADE,
    mode       text        NOT NULL,
    version    integer     NOT NULL CHECK (version > 0),
    updated_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT github_automation_mode_is_known CHECK (mode IN ('off', 'test', 'live'))
);

CREATE TABLE github_rule (
    id           uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id      uuid    NOT NULL REFERENCES github_automation(team_id) ON DELETE CASCADE,
    position     integer NOT NULL,
    trigger      text    NOT NULL,
    from_mode    text    NOT NULL,
    closing_only boolean NOT NULL,
    repo         text,
    to_status_id uuid    REFERENCES status(id) ON DELETE SET NULL,
    enabled      boolean NOT NULL,

    CONSTRAINT github_rule_from_mode_is_known CHECK (from_mode IN ('any', 'earlier', 'listed')),
    CONSTRAINT github_rule_order UNIQUE (team_id, position)
);

CREATE INDEX github_rule_to_status_idx ON github_rule (to_status_id) WHERE to_status_id IS NOT NULL;

CREATE TABLE github_rule_from (
    rule_id   uuid NOT NULL REFERENCES github_rule(id) ON DELETE CASCADE,
    status_id uuid NOT NULL REFERENCES status(id) ON DELETE CASCADE,

    PRIMARY KEY (rule_id, status_id)
);

CREATE INDEX github_rule_from_status_idx ON github_rule_from (status_id);

ALTER TABLE github_event
    ADD COLUMN outcome     text,
    ADD COLUMN reason      text,
    ADD COLUMN from_status text,
    ADD COLUMN to_status   text,
    ADD CONSTRAINT github_event_outcome_is_known
        CHECK (outcome IS NULL OR outcome IN ('moved', 'would_move', 'not_moved')),
    ADD CONSTRAINT github_event_outcome_is_handled
        CHECK (outcome IS NULL OR handled_at IS NOT NULL);

-- +migrate Down

ALTER TABLE github_event
    DROP CONSTRAINT github_event_outcome_is_handled,
    DROP CONSTRAINT github_event_outcome_is_known,
    DROP COLUMN to_status,
    DROP COLUMN from_status,
    DROP COLUMN reason,
    DROP COLUMN outcome;

DROP TABLE github_rule_from;
DROP TABLE github_rule;
DROP TABLE github_automation;
