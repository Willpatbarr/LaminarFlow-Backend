-- The dashboard: each account's boxes of pinned pieces, so every device and every agent
-- working for the person sees and changes the same one.
--
-- One row per version, not one row per account. The newest version is the dashboard; the
-- ones before it are what "undo that" goes back to after an agent gets it wrong. Only the
-- newest fifty are kept (internal/dashboard prunes as it writes), so an account's history is bounded.
-- No row at all is an empty dashboard, version 0: nothing is seeded, the person sets it up.
--
-- layout is jsonb rather than tables of boxes and pieces: it is always read whole and
-- written whole, and its members are order plus references. The references (a project, a
-- status, a pinned ticket) are ids with no foreign key on purpose: deleting a ticket must
-- not be refused by a pin, and a piece whose subject is gone says so rather than vanishing.

-- +migrate Up

CREATE TABLE dashboard (
    account_id uuid        NOT NULL REFERENCES account(id) ON DELETE CASCADE,
    version    integer     NOT NULL CHECK (version > 0),
    layout     jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (account_id, version),

    CONSTRAINT dashboard_layout_is_array CHECK (jsonb_typeof(layout) = 'array')
);

COMMENT ON TABLE dashboard IS
    'One row per version of an account''s dashboard. The newest is the dashboard; the rest are for undo.';

-- +migrate Down

DROP TABLE dashboard;
