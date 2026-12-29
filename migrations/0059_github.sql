-- GitHub polling: what GitHub said, kept so a restart neither forgets nor repeats it.
-- docs/adr/0010-github-polling.md is the decision.
--
--
-- github_feed: how far each feed of each repository has been read
--
-- A repository is read as four feeds (push, pull, commit, run). cursor is the newest thing
-- seen on that feed, in the feed's own terms: an activity id, a time, or a sha. A feed with
-- no row has never been read. Its first read records links and CI but announces nothing,
-- so connecting a repository does not replay its history onto the board.
--
--
-- github_link: a ticket and one branch, pull request or commit that names it
--
-- ref is the branch name, the pull request's number, or the sha. head_sha is the commit CI
-- ran on, which is how a link finds its runs. A repository is not tied to a project: ticket
-- ids are unique in a workspace, and one repository may carry several projects' tickets.
--
--
-- github_run: the newest state of each workflow run
--
-- Not tied to a ticket: a run is about a commit, and any number of links may be too.
--
--
-- github_event: something happened that may move a ticket
--
-- key names the occurrence ("pull:owner/repo:12:opened"), and UNIQUE (ticket_id, key) is
-- what makes each count once however often a poll sees it. handled_at is null until it has
-- been acted on, so a crash between the two is picked up by the next poll.
--
-- trigger has no CHECK, on purpose. What the triggers are is a fact about the code, held in
-- one list there, and adding one should not need a migration.

-- +migrate Up

CREATE TABLE github_feed (
    repo       text        NOT NULL,
    feed       text        NOT NULL,
    cursor     text        NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (repo, feed),
    CONSTRAINT github_feed_is_known CHECK (feed IN ('push', 'pull', 'commit', 'run'))
);

CREATE TABLE github_link (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id   uuid        NOT NULL REFERENCES ticket(id) ON DELETE CASCADE,
    repo        text        NOT NULL,
    kind        text        NOT NULL,
    ref         text        NOT NULL,
    title       text        NOT NULL DEFAULT '',
    url         text        NOT NULL,
    state       text,
    head_sha    text        NOT NULL,
    occurred_at timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT github_link_once UNIQUE (ticket_id, repo, kind, ref),
    CONSTRAINT github_link_kind_is_known CHECK (kind IN ('branch', 'pull', 'commit')),
    CONSTRAINT github_link_state_is_a_pulls
        CHECK ((kind = 'pull') = (state IS NOT NULL)
               AND (state IS NULL OR state IN ('draft', 'open', 'merged', 'closed')))
);

-- "Which tickets does this run belong to."
CREATE INDEX github_link_sha_idx ON github_link (repo, head_sha);

CREATE TABLE github_run (
    repo       text        NOT NULL,
    run_id     bigint      NOT NULL,
    attempt    integer     NOT NULL,
    workflow   text        NOT NULL,
    head_sha   text        NOT NULL,
    status     text        NOT NULL,
    conclusion text,
    url        text        NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,

    PRIMARY KEY (repo, run_id)
);

CREATE INDEX github_run_sha_idx ON github_run (repo, head_sha);

CREATE TABLE github_event (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id   uuid        NOT NULL REFERENCES ticket(id) ON DELETE CASCADE,
    key         text        NOT NULL,
    trigger     text        NOT NULL,
    repo        text        NOT NULL,
    closing     boolean     NOT NULL DEFAULT false,
    url         text        NOT NULL,
    occurred_at timestamptz NOT NULL,
    handled_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT github_event_once UNIQUE (ticket_id, key)
);

CREATE INDEX github_event_pending_idx ON github_event (occurred_at) WHERE handled_at IS NULL;

COMMENT ON TABLE github_event IS
    'One occurrence on GitHub that may move a ticket. Unique per ticket and key, so it counts once.';

-- +migrate Down

DROP TABLE github_event;
DROP TABLE github_run;
DROP TABLE github_link;
DROP TABLE github_feed;
