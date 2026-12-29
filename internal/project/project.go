/*
╔═ project.go ══════════════════════════════════════════════════════════════════════════
║  project · creation, and the board a project cannot render without
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Service         struct
║      Project         struct
║      Column          struct
║      CreateParams    struct
║      ErrNotFound     error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  POST /api/v1/projects
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

// Package project creates projects, and seeds the board one starts with.
//
// LAM-43, second of two bootstrap points. The ticket was written as though seeding were
// one hook on team creation, and board is project-scoped - so the obligation is real
// and fires somewhere else. Splitting it here rather than widening team creation is
// what makes each hook seed only rows its own entity owns.
//
// The two are not independent. A board's columns map to statuses through
// board_column_status, which carries a composite team_id, so a seeded board can only
// map statuses belonging to its own project's team - which means the team bootstrap has
// to have run first. It has, by the time any project exists: internal/team seeds inside
// the transaction that creates the team.
package project

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/board"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/search"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/textlimit"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound covers a team that is absent or outside the caller's reach.
var ErrNotFound = errors.New("project: not found")

// MaxNameLength is the longest a project's name may be, in characters; the same number
// and the same reasoning as team.MaxNameLength.
const MaxNameLength = 100

// defaultBoardName is the board every project starts with. One board, not a set: 0025
// is explicit that nothing privileges one board over another and there is no default
// flag, so this is simply the first one, and a team that wants three makes two more.
const defaultBoardName = "Board"

// defaultGroupBy is board.group_by's only legal value today. 0025's CHECK holds exactly
// 'status', and LAM-52's board.column_sources registry offers exactly the same set -
// internal/setting's tests assert the two agree, so this constant cannot drift past
// either of them without something failing.
const defaultGroupBy = "status"

/*
┏━ Column ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  one column of the project's board, and the status it shows
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      ID          string
┃      Name        string
┃      Position    int
┃      StatusID    string      the first when it holds several, "" when none
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Create · attachBoards
*/

type Column struct {
	ID       string
	Name     string
	Position int
	StatusID string
}

/*
┏━ Project ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  a project, and its board
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      ID          string
┃      TeamID      string
┃      Name        string
┃      Key         string      the letters of its ticket ids; "" only for a row written around Create
┃      BoardID     string      empty when bare
┃      Columns     []Column    the board's, in its order
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Create · Get · List · Update · Delete
*/

type Project struct {
	ID        string
	TeamID    string
	Name      string
	Key       string
	BoardID   string
	Columns   []Column
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CreateParams is a new project's writable state plus the same bootstrap choice team
// creation offers, for the same importer.
type CreateParams struct {
	TeamID string
	Name   string
	Bare   bool

	// Key is the letters of the project's ticket ids (0054). "" means choose one from
	// the name; a key that is given must be valid and free in the workspace.
	Key string
}

/*
┏━ Service ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  project creation, and its board bootstrap
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      pool     *pgxpool.Pool    unexported, no reach-through
┣━ methods ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Create(ctx, accountID, CreateParams)   →  Project, error
┃      Get(ctx, accountID, id)                →  Project, error
┃      Update(ctx, accountID, id, UpdateParams)  →  Project, error
┃      WorkspaceID(ctx, projectID)            →  string, error
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      NewService                  one per process
*/

// Writes are guarded, reads are not - see boundary_test.go, and internal/team's for the
// argument. project is joined by every scoping predicate here and written by exactly
// one function.
type Service struct {
	pool *pgxpool.Pool
}

// NewService returns a Service creating projects through pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

/*
┌─ project ───────────────────────────────────────
│  creates a project and the board it renders with
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      p            CreateParams
├─ out ───────────────────────────────────────────
│      Project                   with its board
│      error                     ErrNotFound · *textlimit.FieldError
│                                ErrKeyInvalid · ErrKeyTaken
├─ example ───────────────────────────────────────
│      "Core"  →  key COR, a board with 3 columns
*/

// Create is one transaction: the project, its board, the board's columns and their
// status mappings, or none of them.
//
// A project with no board is legal and must render - 0025 says so - so the board is a
// convenience rather than an invariant. It is seeded anyway because a project whose
// board view is empty on the first visit looks broken, and because the columns can only
// be built from the team's statuses, which is knowledge this is the last place to have.
func (s *Service) Create(ctx context.Context, accountID string, p CreateParams) (Project, error) {
	if err := textlimit.Line("name", p.Name, MaxNameLength); err != nil {
		return Project{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("project: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// The workspace is read first because the key is unique within it, and chooseKey
	// needs to know which one to lock. The same membership join the INSERT carries, so a
	// team the caller cannot reach is refused here, before anything is locked.
	var workspaceID string
	err = tx.QueryRow(ctx,
		`SELECT tm.workspace_id::text
		   FROM team tm
		  WHERE `+account.InTeam("tm.id", "$2::uuid")+` AND tm.id = $1::uuid`,
		p.TeamID, accountID,
	).Scan(&workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("project: workspace of team: %w", err)
	}

	key, err := chooseKey(ctx, tx, workspaceID, "", p.Key, p.Name)
	if err != nil {
		return Project{}, err
	}

	var pr Project
	err = tx.QueryRow(ctx,
		`INSERT INTO project (team_id, name, key)
		 SELECT tm.id, $2, $4
		   FROM team tm
		  WHERE `+account.InTeam("tm.id", "$3::uuid")+` AND tm.id = $1::uuid
		 RETURNING id::text, team_id::text, name, coalesce(key, ''), created_at, updated_at`,
		p.TeamID, p.Name, accountID, key,
	).Scan(&pr.ID, &pr.TeamID, &pr.Name, &pr.Key, &pr.CreatedAt, &pr.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("project: insert: %w", err)
	}

	// In the transaction that creates the project, so the index cannot lack a project
	// that exists or hold one that was rolled back (ADR 0001).
	if err := search.IndexProject(ctx, tx, pr.ID); err != nil {
		return Project{}, err
	}

	if !p.Bare {
		if err := seedBoard(ctx, tx, &pr); err != nil {
			return Project{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("project: commit: %w", err)
	}

	return pr, nil
}

/*
┌─ project ───────────────────────────────────────
│  one project the caller may see
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      id           string
├─ out ───────────────────────────────────────────
│      Project                   with its board
│      error                     ErrNotFound
*/

func (s *Service) Get(ctx context.Context, accountID, id string) (Project, error) {
	var pr Project

	err := s.pool.QueryRow(ctx,
		`SELECT p.id::text, p.team_id::text, p.name, coalesce(p.key, ''), p.created_at, p.updated_at
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		   AND `+account.InTeam("tm.id", "$2::uuid")+`
		  WHERE p.id = $1::uuid`,
		id, accountID,
	).Scan(&pr.ID, &pr.TeamID, &pr.Name, &pr.Key, &pr.CreatedAt, &pr.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("project: get: %w", err)
	}

	if err := attachBoards(ctx, s.pool, []*Project{&pr}); err != nil {
		return Project{}, err
	}

	return pr, nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// attachBoards fills BoardID and Columns on every project, in one statement however many
// there are. Without them a client takes the project for a bare one (LBE-61).
//
// Nothing marks the seeded board (0025), so a project's board is its oldest: the seeded
// one while it exists, and the next after that. A project with no board is left as it is.
func attachBoards(ctx context.Context, q querier, projects []*Project) error {
	if len(projects) == 0 {
		return nil
	}

	ids := make([]string, len(projects))
	byID := make(map[string]*Project, len(projects))
	for i, pr := range projects {
		ids[i] = pr.ID
		byID[pr.ID] = pr
	}

	rows, err := q.Query(ctx,
		`SELECT b.project_id::text, b.id::text, c.id::text, c.name, c.position,
		        coalesce((SELECT s.id::text
		                    FROM board_column_status bcs
		                    JOIN status s ON s.id = bcs.status_id
		                   WHERE bcs.board_column_id = c.id
		                   ORDER BY bcs.position, s.position, s.id LIMIT 1), '')
		   FROM (SELECT DISTINCT ON (project_id) id, project_id
		           FROM board WHERE project_id = ANY($1::uuid[])
		          ORDER BY project_id, created_at, id) b
		   LEFT JOIN board_column c ON c.board_id = b.id
		  ORDER BY b.id, c.position, c.id`, ids)
	if err != nil {
		return fmt.Errorf("project: boards: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			projectID, boardID, statusID string
			columnID, name               *string
			position                     *int
		)
		if err := rows.Scan(&projectID, &boardID, &columnID, &name, &position, &statusID); err != nil {
			return fmt.Errorf("project: boards scan: %w", err)
		}

		pr := byID[projectID]
		pr.BoardID = boardID
		// A board with no columns is still a row here, with nothing in the column's place.
		if columnID != nil {
			pr.Columns = append(pr.Columns, Column{ID: *columnID, Name: *name, Position: *position, StatusID: statusID})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("project: boards rows: %w", err)
	}

	return nil
}

// UpdateParams is what a project write may change. Name is always written; Key is left
// alone when nil, so a client that has never heard of keys cannot clear or change one by
// renaming a project.
type UpdateParams struct {
	Name string
	Key  *string
}

/*
┌─ project ───────────────────────────────────────
│  renames a project, and may change its key
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      id           string
│      p            UpdateParams    Key nil = leave the key alone
├─ out ───────────────────────────────────────────
│      Project                   as written, with its board
│      error                     ErrNotFound · *textlimit.FieldError
│                                ErrKeyInvalid · ErrKeyTaken
├─ example ───────────────────────────────────────
│      Key "MOB" on MMA  →  MMA-12 is now MOB-12
*/

// Update is LAM-149's rename, plus the key (0054). Project names are not unique (0006),
// so a name has no collision error; a key has. No version column: last write wins, like
// a milestone.
//
// Changing the key changes the id of every ticket in the project, because a ticket
// stores its number and reads the letters from here. The numbers do not move.
func (s *Service) Update(ctx context.Context, accountID, id string, p UpdateParams) (Project, error) {
	if err := textlimit.Required("name", p.Name, MaxNameLength); err != nil {
		return Project{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("project: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// Locked, so the name compared is the name the UPDATE below replaces.
	var workspaceID, stored string
	err = tx.QueryRow(ctx,
		`SELECT tm.workspace_id::text, p.name
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		   AND `+account.InTeam("tm.id", "$2::uuid")+`
		  WHERE p.id = $1::uuid
		    FOR UPDATE OF p`,
		id, accountID,
	).Scan(&workspaceID, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("project: read before: %w", err)
	}
	if err := textlimit.ChangedLine("name", p.Name, stored, MaxNameLength); err != nil {
		return Project{}, err
	}

	if p.Key != nil {
		// An empty key is not "choose one for me" here, as it is on Create: a project
		// that has a key keeps it unless it is given another.
		if *p.Key == "" {
			return Project{}, ErrKeyInvalid
		}
		if _, err := chooseKey(ctx, tx, workspaceID, id, *p.Key, p.Name); err != nil {
			return Project{}, err
		}
	}

	tag, err := tx.Exec(ctx,
		`UPDATE project p
		    SET name = $2, key = coalesce($4, p.key), updated_at = now()
		  WHERE p.id = $1::uuid
		    AND EXISTS (SELECT 1 FROM team tm
		                 WHERE `+account.InTeam("tm.id", "$3::uuid")+` AND tm.id = p.team_id)`,
		id, p.Name, accountID, p.Key)
	if err != nil {
		return Project{}, fmt.Errorf("project: update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Project{}, ErrNotFound
	}

	// The search row holds the name, so a rename rewrites it in the same transaction, or
	// search keeps finding the project by its old name and never by its new one (LBE-70).
	if err := search.ClearProject(ctx, tx, id); err != nil {
		return Project{}, err
	}
	if err := search.IndexProject(ctx, tx, id); err != nil {
		return Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("project: commit: %w", err)
	}

	return s.Get(ctx, accountID, id)
}

// Rename is Update for a caller that only has a name.
func (s *Service) Rename(ctx context.Context, accountID, id, name string) (Project, error) {
	return s.Update(ctx, accountID, id, UpdateParams{Name: name})
}

// seedBoard writes the board, one column per team status, and the mapping between them.
//
// The order is forced by the schema rather than chosen: board_column_status references
// board_column (id, team_id) and status (id, team_id), so a mapping written before its
// column is a foreign key violation. 0025's chain is what makes a column unable to hold
// another team's status, and it is also what makes this sequence the only one.
//
// A team created Bare has no statuses, so the board gets no columns. That is legal and
// is what "a project with no board is legal" already implies one level down.
//
// When the team's boards share their columns (0062), the board gets those instead.
func seedBoard(ctx context.Context, tx pgx.Tx, pr *Project) error {
	statuses, err := team.Statuses(ctx, tx, pr.TeamID)
	if err != nil {
		return err
	}

	err = tx.QueryRow(ctx,
		`INSERT INTO board (project_id, team_id, name, group_by)
		 VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING id::text`,
		pr.ID, pr.TeamID, defaultBoardName, defaultGroupBy,
	).Scan(&pr.BoardID)
	if err != nil {
		return fmt.Errorf("project: seed board: %w", err)
	}

	filled, err := board.Fill(ctx, tx, pr.TeamID, pr.BoardID)
	if err != nil {
		return err
	}
	if filled {
		return attachBoards(ctx, tx, []*Project{pr})
	}

	for _, st := range statuses {
		col := Column{Name: st.Name, Position: st.Position, StatusID: st.ID}

		// The column takes the status's name and position, so the first board a
		// team sees is the workflow it just configured rather than a second set
		// of names to reconcile with it. Renaming either afterwards does not move
		// the other - they are two rows, and 0025 keeps them that way on purpose.
		err = tx.QueryRow(ctx,
			`INSERT INTO board_column (board_id, team_id, name, position)
			 VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING id::text`,
			pr.BoardID, pr.TeamID, col.Name, col.Position,
		).Scan(&col.ID)
		if err != nil {
			return fmt.Errorf("project: seed column %q: %w", st.Name, err)
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO board_column_status (board_column_id, status_id, team_id)
			 VALUES ($1::uuid, $2::uuid, $3::uuid)`,
			col.ID, col.StatusID, pr.TeamID); err != nil {
			return fmt.Errorf("project: map column %q: %w", st.Name, err)
		}

		pr.Columns = append(pr.Columns, col)
	}

	return nil
}

/*
┌─ project ───────────────────────────────────────
│  the workspace a project belongs to
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      projectID    string
├─ out ───────────────────────────────────────────
│      string                    workspace id
│      error                     ErrNotFound
├─ example ───────────────────────────────────────
│      Core  →  the id of its team's workspace
*/

// WorkspaceID is unscoped by the caller on purpose: it answers where a project lives,
// not whether anyone may see it. Its one caller is the change feed, which asks after a
// ticket write has already committed under the writer's own scoping and needs to know
// which connections the event belongs to. Nothing here is returned to a request.
func (s *Service) WorkspaceID(ctx context.Context, projectID string) (string, error) {
	var id string

	err := s.pool.QueryRow(ctx,
		`SELECT tm.workspace_id::text
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		  WHERE p.id = $1::uuid`, projectID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("project: workspace: %w", err)
	}

	return id, nil
}
