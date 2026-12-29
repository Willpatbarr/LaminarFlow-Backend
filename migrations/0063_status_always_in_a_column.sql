-- +migrate Up

-- Every status of a team is in a column of each of its boards (docs/adr/0012-team-columns.md).
-- The services keep it so from now on; this puts in the ones that were in none, whose tickets
-- were on no board.
--
-- Rule: at the end of the first column, by position, that is not hidden, in the team's order.
-- A board with no columns is left alone.

INSERT INTO board_column_status (board_column_id, status_id, team_id, position)
SELECT c.id, s.id, s.team_id,
       coalesce((SELECT max(m.position) FROM board_column_status m WHERE m.board_column_id = c.id), 0)
           + row_number() OVER (PARTITION BY c.id ORDER BY s.position, s.id)
  FROM board b
  JOIN status s ON s.team_id = b.team_id
 CROSS JOIN LATERAL (SELECT x.id FROM board_column x WHERE x.board_id = b.id
                      ORDER BY x.is_visible DESC, x.position, x.id LIMIT 1) c
 WHERE NOT EXISTS (SELECT 1 FROM board_column_status m JOIN board_column o ON o.id = m.board_column_id
                    WHERE o.board_id = b.id AND m.status_id = s.id);

INSERT INTO team_column_status (team_id, team_column_id, status_id, position)
SELECT s.team_id, c.id, s.id,
       coalesce((SELECT max(m.position) FROM team_column_status m WHERE m.team_column_id = c.id), 0)
           + row_number() OVER (PARTITION BY c.id ORDER BY s.position, s.id)
  FROM team_board b
  JOIN status s ON s.team_id = b.team_id
 CROSS JOIN LATERAL (SELECT x.id FROM team_column x WHERE x.team_id = b.team_id
                      ORDER BY x.is_visible DESC, x.position, x.id LIMIT 1) c
 WHERE NOT EXISTS (SELECT 1 FROM team_column_status m WHERE m.status_id = s.id);

-- +migrate Down

-- Which statuses were in no column is not kept; nothing to undo.
SELECT 1;
