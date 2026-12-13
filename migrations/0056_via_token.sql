-- LFW-109: which API token made a change.
--
-- A token acts as its owner, so activity.actor_id and comment.author_id said only "this
-- account". A person who lets an agent work with their own token could not tell the
-- agent's changes from their own: both read "You". The token is now recorded beside the
-- account.
--
--
-- An id and a copy of the label
--
-- via_token_id is the token, via_token_label its label as it was when the write was made.
-- The label is a snapshot (as 0048 does for status names) for two reasons: api_token is
-- read only by internal/auth (sqlguard), so a reader could not join to it; and the name
-- must outlive the token. A revoked token keeps its row (0038), but deleting the account
-- cascades its tokens away (0008), and the entry should still say which token it was.
--
-- Both null for a write made with a browser or app session, or with no account at all.
-- A CHECK keeps the pair honest: an id never comes without its label. The label may
-- outlive the id (the token row is gone), which is why the reverse is not required.
--
-- Nothing secret is stored: not the prefix, not the hash. Only what the token list
-- already shows its owner.
--
--
-- ON DELETE SET NULL, and the index it needs
--
-- Deleting a token row must not delete history, so SET NULL. That needs an index on the
-- child to find the rows (migrations/README.md), partial because most rows are session
-- writes with no token. No query reads by token yet.
--
-- Comments record the token that created them (a plain comment or a review request).
-- An edit does not change it: only the author may edit, and the body's history is not
-- kept anyway.
--
-- Old rows stay null: what token made them was never stored and cannot be recovered.

-- +migrate Up

ALTER TABLE activity
    ADD COLUMN via_token_id    uuid REFERENCES api_token(id) ON DELETE SET NULL,
    ADD COLUMN via_token_label text,
    ADD CONSTRAINT activity_via_token_has_label
        CHECK (via_token_id IS NULL OR via_token_label IS NOT NULL);

CREATE INDEX activity_via_token_idx ON activity (via_token_id) WHERE via_token_id IS NOT NULL;

ALTER TABLE comment
    ADD COLUMN via_token_id    uuid REFERENCES api_token(id) ON DELETE SET NULL,
    ADD COLUMN via_token_label text,
    ADD CONSTRAINT comment_via_token_has_label
        CHECK (via_token_id IS NULL OR via_token_label IS NOT NULL);

CREATE INDEX comment_via_token_idx ON comment (via_token_id) WHERE via_token_id IS NOT NULL;

COMMENT ON COLUMN activity.via_token_id IS
    'The API token the change was made with; null for a session write, and after the token row is deleted.';
COMMENT ON COLUMN activity.via_token_label IS
    'The token''s label when the change was made, kept after the token is revoked or deleted. Null for a session write.';
COMMENT ON COLUMN comment.via_token_id IS
    'The API token the comment was created with; null for a session write, and after the token row is deleted.';
COMMENT ON COLUMN comment.via_token_label IS
    'The token''s label when the comment was created, kept after the token is revoked or deleted. Null for a session write.';

-- +migrate Down

DROP INDEX comment_via_token_idx;

ALTER TABLE comment
    DROP CONSTRAINT comment_via_token_has_label,
    DROP COLUMN via_token_label,
    DROP COLUMN via_token_id;

DROP INDEX activity_via_token_idx;

ALTER TABLE activity
    DROP CONSTRAINT activity_via_token_has_label,
    DROP COLUMN via_token_label,
    DROP COLUMN via_token_id;
