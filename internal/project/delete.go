/*
╔═ delete.go ═══════════════════════════════════════════════════════════════════════════
║  project · deleting one, for good
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      (*Service).Delete
║      (*Service).DeletePreview · DeletePreview
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  DELETE /api/v1/projects/{id} · GET /api/v1/projects/{id}/delete-preview
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package project

import (
	"context"
	"errors"
	"fmt"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"

	"github.com/jackc/pgx/v5"
)

/*
┌─ project ───────────────────────────────────────
│  deletes a project and everything that is only its own
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      id           string
│      before       func(ctx, tx, Project) error    run in the same transaction, first
├─ out ───────────────────────────────────────────
│      Project                   as it was, with its board
│      error                     ErrNotFound · whatever a before returned
*/

// Delete takes the project's tickets (with their comments and history), epics, sprints,
// milestones, boards, folders and saved views (LFS-86, 0057) with it: each hangs off the
// project by a CASCADE. There
// is no undo but a backup, which is why a person is asked to type the name first, and why
// no MCP tool does this.
//
// What must not go with it is the caller's to save in before: the documents, which the
// schema would leave filed nowhere and out of search, and the names of uploaded files,
// which nothing else remembers once their rows are gone. Its box on
// people's dashboards has no foreign key to go by, so the caller takes that off there too
// (LBE-72).
func (s *Service) Delete(ctx context.Context, accountID, id string, before ...func(ctx context.Context, tx pgx.Tx, p Project) error) (Project, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("project: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var pr Project
	err = tx.QueryRow(ctx,
		`SELECT p.id::text, p.team_id::text, p.name, coalesce(p.key, ''), p.created_at, p.updated_at
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		   AND `+account.InTeam("tm.id", "$2::uuid")+`
		  WHERE p.id = $1::uuid
		    FOR UPDATE OF p`,
		id, accountID,
	).Scan(&pr.ID, &pr.TeamID, &pr.Name, &pr.Key, &pr.CreatedAt, &pr.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("project: delete read: %w", err)
	}
	if err := attachBoards(ctx, tx, []*Project{&pr}); err != nil {
		return Project{}, err
	}

	for _, f := range before {
		if err := f(ctx, tx, pr); err != nil {
			return Project{}, err
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM project WHERE id = $1::uuid`, id); err != nil {
		return Project{}, fmt.Errorf("project: delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("project: commit: %w", err)
	}

	return pr, nil
}

// DeletePreview is what Delete would take of this package's neighbours: the rows hanging off
// the project by the CASCADEs Delete relies on. Tickets, documents and folders are counted by
// their own packages (ticket.Census, document.ProjectCensus), which alone may read them.
type DeletePreview struct {
	Epics      int
	Sprints    int
	Milestones int
	Boards     int
	SavedViews int
	// Of SavedViews, those the caller does not own, a team's own view (no owner) among them.
	SavedViewsOthers int
}

/*
┌─ project ───────────────────────────────────────
│  what deleting a project the caller may see would take, without deleting it
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      id           string
├─ out ───────────────────────────────────────────
│      DeletePreview             counts, archived rows included
│      error                     ErrNotFound
*/

// takenView is a saved view v that a delete of project p takes: one of the project, by
// 0057's CASCADE, or a team-wide one of one of its boards, by the board's (0027).
const takenView = `(v.project_id = p.id OR v.board_id IN (SELECT b.id FROM board b WHERE b.project_id = p.id))`

func (s *Service) DeletePreview(ctx context.Context, accountID, id string) (DeletePreview, error) {
	var d DeletePreview

	err := s.pool.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM epic WHERE project_id = p.id),
		        (SELECT count(*) FROM sprint WHERE project_id = p.id),
		        (SELECT count(*) FROM milestone WHERE project_id = p.id),
		        (SELECT count(*) FROM board WHERE project_id = p.id),
		        (SELECT count(*) FROM saved_view v WHERE `+takenView+`),
		        (SELECT count(*) FROM saved_view v WHERE `+takenView+` AND v.owner_account_id IS DISTINCT FROM $2::uuid)
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		   AND `+account.InTeam("tm.id", "$2::uuid")+`
		  WHERE p.id = $1::uuid`,
		id, accountID,
	).Scan(&d.Epics, &d.Sprints, &d.Milestones, &d.Boards, &d.SavedViews, &d.SavedViewsOthers)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeletePreview{}, ErrNotFound
	}
	if err != nil {
		return DeletePreview{}, fmt.Errorf("project: delete preview: %w", err)
	}

	return d, nil
}
