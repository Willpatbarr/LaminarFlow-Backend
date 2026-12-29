-- One set of board columns for a whole team, and an order for the statuses in a column.
-- docs/adr/0012-team-columns.md is the decision.
--
--
-- team_board: one row per team that has saved its columns
--
-- A team with no row is as before: every board has its own. Once there is a row, every
-- board of the team holds a copy of team_column, and a write to either reaches all of them
-- in one transaction (internal/board). version is the precondition token for a save, which
-- replaces the whole list. The row is also the lock such a write takes first.
--
-- The boards keep real rows of their own, not a view of the team's: a board that stops
-- following, when projects may have their own columns, already has everything it needs.
--
--
-- board_column.team_column_id
--
-- Which of the team's columns this one is a copy of, so that a save updates it in place and
-- its id, which clients hold, survives a rename or a move.
--
--
-- board_column_status.position
--
-- A column's statuses were read in the team's status order. They now have their own, and
-- start with the one they were shown in.

-- +migrate Up

CREATE TABLE team_board (
    team_id    uuid        PRIMARY KEY REFERENCES team(id) ON DELETE CASCADE,
    version    integer     NOT NULL CHECK (version > 0),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE team_column (
    id         uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id    uuid    NOT NULL REFERENCES team_board(team_id) ON DELETE CASCADE,
    name       text    NOT NULL,
    position   integer NOT NULL,
    is_visible boolean NOT NULL DEFAULT true,

    CONSTRAINT team_column_id_team_key UNIQUE (id, team_id)
);

CREATE INDEX team_column_team_position_idx ON team_column (team_id, position);

-- A status is in one column of a team, which the key says outright.
CREATE TABLE team_column_status (
    team_id        uuid    NOT NULL,
    status_id      uuid    NOT NULL,
    team_column_id uuid    NOT NULL,
    position       integer NOT NULL,

    PRIMARY KEY (status_id),
    CONSTRAINT team_column_status_column_fkey FOREIGN KEY (team_column_id, team_id)
        REFERENCES team_column (id, team_id) ON DELETE CASCADE,
    CONSTRAINT team_column_status_status_fkey FOREIGN KEY (status_id, team_id)
        REFERENCES status (id, team_id) ON DELETE CASCADE
);

CREATE INDEX team_column_status_column_idx ON team_column_status (team_column_id, position);

ALTER TABLE board_column
    ADD COLUMN team_column_id uuid,
    ADD CONSTRAINT board_column_team_column_fkey FOREIGN KEY (team_column_id, team_id)
        REFERENCES team_column (id, team_id) ON DELETE SET NULL (team_column_id),
    ADD CONSTRAINT board_column_team_column_once UNIQUE (board_id, team_column_id);

CREATE INDEX board_column_team_column_idx ON board_column (team_column_id) WHERE team_column_id IS NOT NULL;

ALTER TABLE board_column_status ADD COLUMN position integer NOT NULL DEFAULT 0;

UPDATE board_column_status m
   SET position = o.place
  FROM (SELECT x.board_column_id, x.status_id,
               row_number() OVER (PARTITION BY x.board_column_id ORDER BY s.position, s.id) AS place
          FROM board_column_status x JOIN status s ON s.id = x.status_id) o
 WHERE m.board_column_id = o.board_column_id AND m.status_id = o.status_id;

-- +migrate Down

ALTER TABLE board_column_status DROP COLUMN position;

ALTER TABLE board_column
    DROP CONSTRAINT board_column_team_column_once,
    DROP CONSTRAINT board_column_team_column_fkey,
    DROP COLUMN team_column_id;

DROP TABLE team_column_status;
DROP TABLE team_column;
DROP TABLE team_board;
