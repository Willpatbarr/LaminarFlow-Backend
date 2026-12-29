/*
╔═ team.go ═════════════════════════════════════════════════════════════════════════════
║  board · the columns every board of a team shares
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      TeamColumns                struct
║      TeamColumn                 struct
║      Service.TeamColumns        method
║      Service.SaveTeamColumns    method
║      SavedColumns               struct
║      Fill                       func
║      ErrTeamNotFound            error
║      ErrTeamColumnsStale        error
║      ErrNoTeamColumns           error
║      TeamColumnError            error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api      →  GET · PUT /api/v1/teams/{id}/board-columns
║      internal/project  →  Fill, for a new project's board
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package board

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/textlimit"

	"github.com/jackc/pgx/v5"
)

// MaxTeamColumns is the most columns a team may have.
const MaxTeamColumns = 50

var (
	// ErrTeamNotFound is a team that is absent or not one of the caller's.
	ErrTeamNotFound = errors.New("board: no such team")

	// ErrTeamColumnsStale is a save made from a version that is no longer the stored one.
	ErrTeamColumnsStale = errors.New("board: the team's columns have changed")

	// ErrNoTeamColumns is a save with no column to hold the team's statuses.
	ErrNoTeamColumns = errors.New("board: the team's statuses need a column")
)

// TeamColumnError is a column SaveTeamColumns refuses. Status is the index in its
// StatusIDs, or -1 when it is the column itself.
type TeamColumnError struct {
	Kind   error
	Index  int
	Status int
}

func (e *TeamColumnError) Error() string { return fmt.Sprintf("%v (columns[%d])", e.Kind, e.Index) }
func (e *TeamColumnError) Unwrap() error { return e.Kind }

// TeamColumn is one of a team's columns. ID is empty for one that was never saved.
type TeamColumn struct {
	ID        string
	Name      string
	IsVisible bool
	StatusIDs []string // in the order their cards are shown
}

// TeamColumns is a team's columns, in order. Version 0 was never saved: the columns are
// those of the team's oldest board, and each board still has its own.
type TeamColumns struct {
	Version int
	Columns []TeamColumn

	// Boards is how many boards the team has, and Differ how many of them a save of these
	// columns, as they are, would change.
	Boards int
	Differ int
}

// SavedColumns is what a save did, for the answer and the change feed.
type SavedColumns struct {
	TeamColumns
	WorkspaceID string
	Boards      []Board       // every board of the team, as it now is
	Statuses    []team.Status // those whose place in the team's order changed
}

func reachTeam(ctx context.Context, q querier, accountID, teamID string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT `+account.InTeam("$1::uuid", "$2::uuid"), teamID, accountID).Scan(&ok); err != nil {
		return fmt.Errorf("board: reach team: %w", err)
	}
	if !ok {
		return ErrTeamNotFound
	}

	return nil
}

// lockTeam takes the lock on a team's columns. Zero when it never saved any. Always taken
// before a board's own lock, so that two writes cannot wait on each other.
func lockTeam(ctx context.Context, tx pgx.Tx, teamID string) (version int, err error) {
	err = tx.QueryRow(ctx, `SELECT version FROM team_board WHERE team_id = $1::uuid FOR UPDATE`, teamID).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("board: lock team: %w", err)
	}

	return version, nil
}

// TeamColumns reads a team's columns.
func (s *Service) TeamColumns(ctx context.Context, accountID, teamID string) (TeamColumns, error) {
	if err := reachTeam(ctx, s.pool, accountID, teamID); err != nil {
		return TeamColumns{}, err
	}

	return teamColumns(ctx, s.pool, teamID)
}

func teamColumns(ctx context.Context, q querier, teamID string) (TeamColumns, error) {
	out := TeamColumns{Columns: []TeamColumn{}}
	boards, err := boardsOf(ctx, q, teamID)
	if err != nil {
		return TeamColumns{}, err
	}
	out.Boards = len(boards)

	err = q.QueryRow(ctx, `SELECT version FROM team_board WHERE team_id = $1::uuid`, teamID).Scan(&out.Version)
	switch {
	case errors.Is(err, pgx.ErrNoRows) && len(boards) > 0:
		for _, c := range boards[0].Columns {
			out.Columns = append(out.Columns, TeamColumn{Name: c.Name, IsVisible: c.IsVisible, StatusIDs: c.StatusIDs})
		}
	case errors.Is(err, pgx.ErrNoRows):
		statuses, err := team.Statuses(ctx, q, teamID)
		if err != nil {
			return TeamColumns{}, err
		}
		for _, st := range statuses {
			out.Columns = append(out.Columns, TeamColumn{Name: st.Name, IsVisible: true, StatusIDs: []string{st.ID}})
		}
	case err != nil:
		return TeamColumns{}, fmt.Errorf("board: team columns: %w", err)
	default:
		rows, err := q.Query(ctx,
			`SELECT c.id::text, c.name, c.is_visible,
			        ARRAY(SELECT m.status_id::text FROM team_column_status m WHERE m.team_column_id = c.id ORDER BY m.position, m.status_id)
			   FROM team_column c WHERE c.team_id = $1::uuid ORDER BY c.position, c.id`, teamID)
		if err != nil {
			return TeamColumns{}, fmt.Errorf("board: team columns: %w", err)
		}
		if out.Columns, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (TeamColumn, error) {
			var c TeamColumn
			return c, row.Scan(&c.ID, &c.Name, &c.IsVisible, &c.StatusIDs)
		}); err != nil {
			return TeamColumns{}, fmt.Errorf("board: team columns: %w", err)
		}
	}

	for _, b := range boards {
		if !slices.EqualFunc(b.Columns, out.Columns, func(a Column, b TeamColumn) bool {
			return a.Name == b.Name && a.IsVisible == b.IsVisible && slices.Equal(a.StatusIDs, b.StatusIDs)
		}) {
			out.Differ++
		}
	}

	return out, nil
}

// boardsOf is every board of a team, oldest first, with its columns.
func boardsOf(ctx context.Context, q querier, teamID string) ([]Board, error) {
	rows, err := q.Query(ctx,
		`SELECT `+boardColumns+` FROM board b WHERE b.team_id = $1::uuid ORDER BY b.created_at, b.id`, teamID)
	if err != nil {
		return nil, fmt.Errorf("board: of team: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Board, error) {
		var b Board
		return b, row.Scan(b.dest()...)
	})
	if err != nil {
		return nil, fmt.Errorf("board: of team: %w", err)
	}

	return out, attachColumns(ctx, q, out)
}

/*
┌─ board ─────────────────────────────────────────
│  replaces a team's columns, on every board it has
├─ in ────────────────────────────────────────────
│      version    int             the one the caller read
│      columns    []TeamColumn    the whole list, in order
├─ out ───────────────────────────────────────────
│      SavedColumns               as stored, version + 1
│      error                      ErrTeamNotFound · ErrTeamColumnsStale
│                                 ErrNoTeamColumns · *TeamColumnError
*/

// SaveTeamColumns takes the whole list, because a status moving from one column to another
// is one change and not two. The first save is what makes a team's boards share columns.
//
// A status the list leaves out goes in the first column: every status is always in one. The
// team's own order of its statuses becomes the one they have here, column by column, which
// is what "earlier" means to the GitHub rules and the order every list of them has.
func (s *Service) SaveTeamColumns(ctx context.Context, accountID, teamID string, version int, columns []TeamColumn) (SavedColumns, error) {
	var out SavedColumns
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := reachTeam(ctx, tx, accountID, teamID); err != nil {
			return err
		}
		stored, err := lockTeam(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if stored != version {
			return ErrTeamColumnsStale
		}
		if columns, err = checkTeamColumns(ctx, tx, teamID, columns); err != nil {
			return err
		}
		if stored == 0 {
			tag, err := tx.Exec(ctx, `INSERT INTO team_board (team_id, version) VALUES ($1::uuid, 1) ON CONFLICT DO NOTHING`, teamID)
			if err != nil {
				return fmt.Errorf("board: write team: %w", err)
			}
			if tag.RowsAffected() == 0 { // someone else's first save, a moment ago
				return ErrTeamColumnsStale
			}
		} else if err := touchTeam(ctx, tx, teamID); err != nil {
			return err
		}

		if err := putTeamColumns(ctx, tx, teamID, columns); err != nil {
			return err
		}
		if err := spread(ctx, tx, teamID); err != nil {
			return err
		}
		if out.TeamColumns, err = teamColumns(ctx, tx, teamID); err != nil {
			return err
		}
		if out.Boards, err = boardsOf(ctx, tx, teamID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT workspace_id::text FROM team WHERE id = $1::uuid`, teamID).Scan(&out.WorkspaceID); err != nil {
			return fmt.Errorf("board: workspace: %w", err)
		}
		order := []string{}
		for _, c := range columns {
			order = append(order, c.StatusIDs...)
		}
		out.Statuses, err = team.PutStatusOrder(ctx, tx, teamID, order)

		return err
	})
	if err != nil {
		return SavedColumns{}, err
	}

	return out, nil
}

func touchTeam(ctx context.Context, tx pgx.Tx, teamID string) error {
	if _, err := tx.Exec(ctx,
		`UPDATE team_board SET version = version + 1, updated_at = now() WHERE team_id = $1::uuid`, teamID); err != nil {
		return fmt.Errorf("board: write team: %w", err)
	}

	return nil
}

// checkTeamColumns refuses what cannot be stored, lower-cases the ids, and puts a status that
// is in no column in the first.
func checkTeamColumns(ctx context.Context, tx pgx.Tx, teamID string, columns []TeamColumn) ([]TeamColumn, error) {
	statuses, err := team.Statuses(ctx, tx, teamID)
	if err != nil {
		return nil, err
	}
	known, placed := map[string]bool{}, map[string]bool{}
	for _, st := range statuses {
		known[st.ID] = true
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM team_column WHERE team_id = $1::uuid`, teamID)
	if err != nil {
		return nil, fmt.Errorf("board: team columns: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("board: team columns: %w", err)
	}

	out := make([]TeamColumn, len(columns))
	for i, c := range columns {
		if err := textlimit.Line("name", c.Name, MaxNameLength); err != nil {
			return nil, &TeamColumnError{Kind: err, Index: i, Status: -1}
		}
		if c.ID = strings.ToLower(c.ID); c.ID != "" {
			at := slices.Index(ids, c.ID)
			if at < 0 { // not this team's, or in the list twice
				return nil, &TeamColumnError{Kind: ErrColumnNotFound, Index: i, Status: -1}
			}
			ids = slices.Delete(ids, at, at+1)
		}
		c.StatusIDs = slices.Clone(c.StatusIDs)
		for j, id := range c.StatusIDs {
			id = strings.ToLower(id)
			if !known[id] {
				return nil, &TeamColumnError{Kind: ErrStatusNotFound, Index: i, Status: j}
			}
			if placed[id] {
				return nil, &TeamColumnError{Kind: ErrStatusMapped, Index: i, Status: j}
			}
			placed[id] = true
			c.StatusIDs[j] = id
		}
		out[i] = c
	}

	first := max(0, slices.IndexFunc(out, func(c TeamColumn) bool { return c.IsVisible }))
	for _, st := range statuses {
		if placed[st.ID] {
			continue
		}
		if len(out) == 0 {
			return nil, ErrNoTeamColumns
		}
		out[first].StatusIDs = append(out[first].StatusIDs, st.ID)
	}

	return out, nil
}

// putTeamColumns makes the team's columns exactly these.
func putTeamColumns(ctx context.Context, tx pgx.Tx, teamID string, columns []TeamColumn) error {
	keep := []string{}
	for _, c := range columns {
		if c.ID != "" {
			keep = append(keep, c.ID)
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM team_column WHERE team_id = $1::uuid AND id <> ALL($2::uuid[])`, teamID, keep); err != nil {
		return fmt.Errorf("board: drop team columns: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM team_column_status WHERE team_id = $1::uuid`, teamID); err != nil {
		return fmt.Errorf("board: clear team statuses: %w", err)
	}

	for i, c := range columns {
		var id string
		if err := tx.QueryRow(ctx,
			`INSERT INTO team_column (id, team_id, name, position, is_visible)
			 VALUES (coalesce(nullif($1, '')::uuid, gen_random_uuid()), $2::uuid, $3, $4, $5)
			 ON CONFLICT (id) DO UPDATE SET name = excluded.name, position = excluded.position, is_visible = excluded.is_visible
			 RETURNING id::text`, c.ID, teamID, c.Name, i+1, c.IsVisible).Scan(&id); err != nil {
			return fmt.Errorf("board: write team column: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO team_column_status (team_id, team_column_id, status_id, position)
			 SELECT $1::uuid, $2::uuid, o.id, o.ord FROM unnest($3::uuid[]) WITH ORDINALITY AS o(id, ord)`,
			teamID, id, c.StatusIDs); err != nil {
			return fmt.Errorf("board: write team statuses: %w", err)
		}
	}

	return nil
}

// spread copies the team's columns to every board it has.
func spread(ctx context.Context, tx pgx.Tx, teamID string) error {
	rows, err := tx.Query(ctx, `SELECT id::text FROM board WHERE team_id = $1::uuid ORDER BY id FOR UPDATE`, teamID)
	if err != nil {
		return fmt.Errorf("board: lock boards: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("board: lock boards: %w", err)
	}
	for _, id := range ids {
		if err := copyTo(ctx, tx, teamID, id); err != nil {
			return err
		}
	}

	return nil
}

// copyTo makes one board's columns the team's. A column that is already a copy is updated
// in place; one that is not yet is taken for the team's column of the same name, so a
// board's columns keep their ids the first time too.
func copyTo(ctx context.Context, tx pgx.Tx, teamID, boardID string) error {
	for _, step := range []struct{ what, sql string }{
		{"adopt", `UPDATE board_column c SET team_column_id = m.team_id
		   FROM (SELECT DISTINCT ON (t.id) t.id AS team_id, c.id
		           FROM team_column t
		           JOIN board_column c ON c.board_id = $2::uuid AND c.team_column_id IS NULL AND lower(c.name) = lower(t.name)
		          WHERE t.team_id = $1::uuid
		            AND NOT EXISTS (SELECT 1 FROM team_column o WHERE o.team_id = t.team_id AND lower(o.name) = lower(t.name)
		                               AND (o.position, o.id) < (t.position, t.id))
		            AND NOT EXISTS (SELECT 1 FROM board_column o WHERE o.board_id = $2::uuid AND o.team_column_id = t.id)
		          ORDER BY t.id, c.position, c.id) m
		  WHERE c.id = m.id`},
		{"drop", `DELETE FROM board_column WHERE board_id = $2::uuid AND team_id = $1::uuid AND team_column_id IS NULL`},
		{"write", `INSERT INTO board_column (board_id, team_id, team_column_id, name, position, is_visible)
		 SELECT $2::uuid, t.team_id, t.id, t.name, t.position, t.is_visible FROM team_column t WHERE t.team_id = $1::uuid
		 ON CONFLICT ON CONSTRAINT board_column_team_column_once DO UPDATE
		    SET name = excluded.name, position = excluded.position, is_visible = excluded.is_visible, updated_at = now()`},
		{"unmap", `DELETE FROM board_column_status m USING board_column c
		  WHERE c.id = m.board_column_id AND c.board_id = $2::uuid AND c.team_id = $1::uuid`},
		{"map", `INSERT INTO board_column_status (board_column_id, status_id, team_id, position)
		 SELECT c.id, m.status_id, m.team_id, m.position
		   FROM team_column_status m JOIN board_column c ON c.board_id = $2::uuid AND c.team_column_id = m.team_column_id
		  WHERE m.team_id = $1::uuid`},
	} {
		if _, err := tx.Exec(ctx, step.sql, teamID, boardID); err != nil {
			return fmt.Errorf("board: copy team columns, %s: %w", step.what, err)
		}
	}

	return nil
}

// Fill gives a new board the team's columns. False when the team has none saved, and the
// board is the caller's to fill.
func Fill(ctx context.Context, tx pgx.Tx, teamID, boardID string) (bool, error) {
	version, err := lockTeam(ctx, tx, teamID)
	if err != nil || version == 0 {
		return false, err
	}

	return true, copyTo(ctx, tx, teamID, boardID)
}

// share follows a write to one board's columns: when the team's boards share theirs, the
// board just written becomes what they all have. Returns the others.
func (s *Service) share(ctx context.Context, tx pgx.Tx, b Board) ([]Board, error) {
	version, err := lockTeam(ctx, tx, b.TeamID)
	if err != nil || version == 0 {
		return nil, err
	}

	rows, err := tx.Query(ctx,
		`SELECT c.id::text, coalesce(c.team_column_id::text, ''), c.name, c.is_visible,
		        ARRAY(SELECT m.status_id::text FROM board_column_status m WHERE m.board_column_id = c.id ORDER BY m.position, m.status_id)
		   FROM board_column c WHERE c.board_id = $1::uuid ORDER BY c.position, c.id`, b.ID)
	if err != nil {
		return nil, fmt.Errorf("board: share: %w", err)
	}
	type mine struct {
		id string
		TeamColumn
	}
	columns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mine, error) {
		var c mine
		return c, row.Scan(&c.id, &c.ID, &c.Name, &c.IsVisible, &c.StatusIDs)
	})
	if err != nil {
		return nil, fmt.Errorf("board: share: %w", err)
	}

	list := make([]TeamColumn, len(columns))
	for i, c := range columns {
		if c.ID == "" { // added just now: it needs one of the team's to be a copy of
			if err := tx.QueryRow(ctx,
				`WITH made AS (INSERT INTO team_column (team_id, name, position) VALUES ($1::uuid, $2, $3) RETURNING id)
				 SELECT id::text FROM made`, b.TeamID, c.Name, i+1).Scan(&c.ID); err != nil {
				return nil, fmt.Errorf("board: share column: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE board_column SET team_column_id = $2::uuid WHERE id = $1::uuid`, c.id, c.ID); err != nil {
				return nil, fmt.Errorf("board: share column: %w", err)
			}
		}
		list[i] = c.TeamColumn
	}

	if err := touchTeam(ctx, tx, b.TeamID); err != nil {
		return nil, err
	}
	if err := putTeamColumns(ctx, tx, b.TeamID, list); err != nil {
		return nil, err
	}
	if err := spread(ctx, tx, b.TeamID); err != nil {
		return nil, err
	}

	all, err := boardsOf(ctx, tx, b.TeamID)

	return slices.DeleteFunc(all, func(o Board) bool { return o.ID == b.ID }), err
}
