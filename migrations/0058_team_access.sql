-- Team invites: team_member becomes the authority, and each team gets an invite code.
-- ADR 0009 is the decision; this file is the schema half and the backfill.
--
--
-- The backfill: nobody loses access at deploy
--
-- Until now every read and write was scoped by workspace_member, and nothing wrote
-- team_member. From this release on, a team's work is reachable only by its members.
-- So every current workspace member becomes a member of every team of that workspace,
-- which is exactly what they could reach the moment before.
--
-- The role carries over: a workspace owner becomes the owner of each team, an admin an
-- admin, a member a member. A workspace with no owner row (0020 allows one) gives its
-- earliest member - created_at, then account_id - the owner role on its teams, so every
-- team that has members has someone who can read and replace its invite code.
--
-- ON CONFLICT DO NOTHING: a team_member row that already exists (a test, a hand-made
-- row, an outside collaborator) keeps its role. Running Up twice adds nothing.
--
-- created_at is the workspace membership's, so "the earliest member" - which an account
-- deletion uses to choose a new owner (ADR 0009) - keeps meaning who came first.
--
--
-- team_invite_code: one current code per team
--
-- A table of its own, not a column on team, so the code is absent from every statement
-- that reads team rows and from anything that copies them (the export lists tables, and
-- leaves this one out - internal/export). team_id is the primary key: one code per team,
-- and replacing it is an UPDATE, so the old code stops working in the same statement
-- that makes the new one.
--
-- Stored readable, not hashed: an owner or admin must be able to read the current code
-- again to give it to someone, which a hash cannot do. ADR 0009 weighs this. The CHECK
-- is the generator's shape - 10 characters from the alphabet without look-alikes (no
-- 0, O, 1, I or L), stored without the dash it is shown with.
--
-- Codes are made lazily, by the first owner or admin who asks for one, rather than here:
-- generating them in SQL would need a second random source and a second copy of the
-- alphabet, and a team nobody invites to never needs one. UNIQUE (code) is the lookup
-- index for a join.
--
--
-- Down drops the code table. It leaves team_member as it is, on purpose: the code before
-- this release never read team_member for access, so the rows are inert there, and
-- deleting them would also delete memberships made since (team creators, joins by code)
-- that a second Up could not reconstruct.

-- +migrate Up

CREATE TABLE team_invite_code (
    team_id    uuid        PRIMARY KEY REFERENCES team(id) ON DELETE CASCADE,
    code       text        NOT NULL,
    created_by uuid        REFERENCES account(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT team_invite_code_code_key UNIQUE (code),
    CONSTRAINT team_invite_code_shape
        CHECK (code ~ '^[23456789ABCDEFGHJKMNPQRSTUVWXYZ]{10}$')
);

-- created_by is ON DELETE SET NULL, so it needs an index for the account-side action.
CREATE INDEX team_invite_code_created_by_idx
    ON team_invite_code (created_by) WHERE created_by IS NOT NULL;

COMMENT ON TABLE team_invite_code IS
    'The current invite code of a team, readable by its owners and admins. Replacing it is an UPDATE. ADR 0009.';

INSERT INTO team_member (team_id, account_id, role, created_at, updated_at)
SELECT t.id, wm.account_id,
       CASE
           WHEN wm.role = 'owner' THEN 'owner'
           WHEN NOT EXISTS (SELECT 1 FROM workspace_member o
                             WHERE o.workspace_id = wm.workspace_id AND o.role = 'owner')
            AND wm.account_id = (SELECT e.account_id FROM workspace_member e
                                  WHERE e.workspace_id = wm.workspace_id
                                  ORDER BY e.created_at, e.account_id LIMIT 1)
               THEN 'owner'
           ELSE wm.role
       END,
       wm.created_at, now()
  FROM team t
  JOIN workspace_member wm ON wm.workspace_id = t.workspace_id
ON CONFLICT (team_id, account_id) DO NOTHING;

-- +migrate Down

DROP TABLE team_invite_code;
