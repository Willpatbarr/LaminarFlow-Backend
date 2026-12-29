/*
╔═ status.go ═══════════════════════════════════════════════════════════════════════════
║  github · a ticket's branches, pull requests, commits and CI
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      TicketStatus            struct
║      Service.TicketStatus    method
║      Service.ProjectStatus   method
║      CIState                 func
║      ErrTicketNotFound       error
║      ErrProjectNotFound      error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  GET /api/v1/tickets/{id}/github
║                       GET /api/v1/projects/{id}/github
║      judge         →  whether CI passed
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"context"
	"errors"
	"fmt"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"

	"github.com/jackc/pgx/v5"
)

// What CI says about a commit, all its runs together.
const (
	CINone      = "none" // no runs
	CIRunning   = "running"
	CIIsPassing = "passed"
	CIIsFailing = "failed"
	CICancelled = "cancelled"
)

// ErrTicketNotFound: no such ticket, or not one of the caller's.
var ErrTicketNotFound = errors.New("github: ticket not found")

// ErrProjectNotFound: no such project, or not one of the caller's.
var ErrProjectNotFound = errors.New("github: project not found")

// maxLinks bounds a ticket's links. The newest are kept.
const maxLinks = 100

// LinkStatus is a link and the CI runs on its newest commit.
type LinkStatus struct {
	Link
	CI   string
	Runs []Run
}

// TicketStatus is everything GitHub has on a ticket, newest first. CI is that of the newest
// link that has any runs.
type TicketStatus struct {
	CI    string
	Links []LinkStatus
}

// CIState sums runs up. A failure is reported while others still run: it will not pass.
func CIState(runs []Run) string {
	state := CINone
	rank := map[string]int{CINone: 0, CIIsPassing: 1, CICancelled: 2, CIRunning: 3, CIIsFailing: 4}
	for _, r := range runs {
		one := CIIsPassing
		switch {
		case r.Status != "completed":
			one = CIRunning
		case Failed(r.Conclusion):
			one = CIIsFailing
		case r.Conclusion == "cancelled":
			one = CICancelled
		}
		if rank[one] > rank[state] {
			state = one
		}
	}

	return state
}

// TicketStatus reads a ticket's links and their CI. An archived ticket's can still be read.
func (s *Service) TicketStatus(ctx context.Context, accountID, ticketID string) (TicketStatus, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT `+account.CanSeeTicket("$1::uuid", "$2::uuid"), ticketID, accountID).Scan(&ok); err != nil {
		return TicketStatus{}, fmt.Errorf("github: reach: %w", err)
	}
	if !ok {
		return TicketStatus{}, ErrTicketNotFound
	}

	all, err := s.statuses(ctx, `l.ticket_id = $1::uuid`, ticketID)
	if err != nil {
		return TicketStatus{}, err
	}
	// The one there is, not all[ticketID]: a uuid may be asked for in capitals.
	for _, st := range all {
		return st, nil
	}

	return TicketStatus{CI: CINone, Links: []LinkStatus{}}, nil
}

// ProjectStatus is TicketStatus for every ticket of a project that has any links, by ticket
// id. Archived tickets are left out.
func (s *Service) ProjectStatus(ctx context.Context, accountID, projectID string) (map[string]TicketStatus, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT `+account.InProjectTeam("$1::uuid", "$2::uuid"), projectID, accountID).Scan(&ok); err != nil {
		return nil, fmt.Errorf("github: reach: %w", err)
	}
	if !ok {
		return nil, ErrProjectNotFound
	}

	return s.statuses(ctx, `l.ticket_id IN (SELECT id FROM ticket WHERE project_id = $1::uuid AND archived_at IS NULL)`, projectID)
}

// statuses reads the links that where picks out of github_link l, with their CI, by ticket id.
// where is SQL of this file's, and id its $1.
func (s *Service) statuses(ctx context.Context, where, id string) (map[string]TicketStatus, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT ticket_id::text, repo, kind, ref, title, url, state, head_sha, occurred_at
		   FROM (SELECT l.*, row_number() OVER (PARTITION BY l.ticket_id ORDER BY l.occurred_at DESC, l.id) AS nth
		           FROM github_link l WHERE `+where+`) newest
		  WHERE nth <= $2 ORDER BY ticket_id, nth`, id, maxLinks)
	if err != nil {
		return nil, fmt.Errorf("github: read links: %w", err)
	}
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Link, error) {
		var l Link
		return l, row.Scan(&l.TicketID, &l.Repo, &l.Kind, &l.Ref, &l.Title, &l.URL, &l.State, &l.HeadSHA, &l.OccurredAt)
	})
	if err != nil {
		return nil, fmt.Errorf("github: read links: %w", err)
	}

	runs, err := s.runsOnLinks(ctx, where, id)
	if err != nil {
		return nil, err
	}

	out := map[string]TicketStatus{}
	for _, l := range links {
		st, ok := out[l.TicketID]
		if !ok {
			st.CI = CINone
		}
		on := runs[l.Repo+" "+l.HeadSHA]
		one := LinkStatus{Link: l, CI: CIState(on), Runs: on}
		st.Links = append(st.Links, one)
		if st.CI == CINone {
			st.CI = one.CI
		}
		out[l.TicketID] = st
	}

	return out, nil
}

// runsOnLinks is every run on the newest commit of the links where picks, by "repo sha".
func (s *Service) runsOnLinks(ctx context.Context, where, id string) (map[string][]Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT repo, run_id, attempt, workflow, head_sha, status, coalesce(conclusion, ''), url, created_at, updated_at
		   FROM github_run r
		  WHERE EXISTS (SELECT 1 FROM github_link l WHERE `+where+` AND l.repo = r.repo AND l.head_sha = r.head_sha)
		  ORDER BY workflow, run_id`, id)
	if err != nil {
		return nil, fmt.Errorf("github: read runs: %w", err)
	}
	defer rows.Close()

	out := map[string][]Run{}
	for rows.Next() {
		var repo string
		var r Run
		if err := rows.Scan(&repo, &r.ID, &r.Attempt, &r.Workflow, &r.HeadSHA, &r.Status, &r.Conclusion, &r.URL, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("github: read runs: %w", err)
		}
		out[repo+" "+r.HeadSHA] = append(out[repo+" "+r.HeadSHA], r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("github: read runs: %w", err)
	}

	return out, nil
}
