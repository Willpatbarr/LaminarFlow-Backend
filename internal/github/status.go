/*
╔═ status.go ═══════════════════════════════════════════════════════════════════════════
║  github · a ticket's branches, pull requests, commits and CI
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      TicketStatus            struct
║      Service.TicketStatus    method
║      CIState                 func
║      ErrTicketNotFound       error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  GET /api/v1/tickets/{id}/github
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

	rows, err := s.pool.Query(ctx,
		`SELECT ticket_id::text, repo, kind, ref, title, url, state, head_sha, occurred_at
		   FROM github_link WHERE ticket_id = $1::uuid ORDER BY occurred_at DESC, id LIMIT $2`, ticketID, maxLinks)
	if err != nil {
		return TicketStatus{}, fmt.Errorf("github: read links: %w", err)
	}
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Link, error) {
		var l Link
		return l, row.Scan(&l.TicketID, &l.Repo, &l.Kind, &l.Ref, &l.Title, &l.URL, &l.State, &l.HeadSHA, &l.OccurredAt)
	})
	if err != nil {
		return TicketStatus{}, fmt.Errorf("github: read links: %w", err)
	}

	runs, err := s.runsOnLinks(ctx, ticketID)
	if err != nil {
		return TicketStatus{}, err
	}

	out := TicketStatus{CI: CINone, Links: make([]LinkStatus, len(links))}
	for i, l := range links {
		on := runs[l.Repo+" "+l.HeadSHA]
		out.Links[i] = LinkStatus{Link: l, CI: CIState(on), Runs: on}
		if out.CI == CINone {
			out.CI = out.Links[i].CI
		}
	}

	return out, nil
}

// runsOnLinks is every run on the newest commit of a ticket's links, by "repo sha".
func (s *Service) runsOnLinks(ctx context.Context, ticketID string) (map[string][]Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT repo, run_id, attempt, workflow, head_sha, status, coalesce(conclusion, ''), url, created_at, updated_at
		   FROM github_run r
		  WHERE EXISTS (SELECT 1 FROM github_link l WHERE l.ticket_id = $1::uuid AND l.repo = r.repo AND l.head_sha = r.head_sha)
		  ORDER BY workflow, run_id`, ticketID)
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
