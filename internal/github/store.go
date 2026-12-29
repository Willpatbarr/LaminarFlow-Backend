/*
╔═ store.go ════════════════════════════════════════════════════════════════════════════
║  github · the rows polling keeps
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Service    struct
║      Link       struct
║      Event      struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      the poller  →  every write
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The feeds, as github_feed names them.
const (
	feedPush   = "push"
	feedPull   = "pull"
	feedCommit = "commit"
	feedRun    = "run"
)

// The kinds of link.
const (
	KindBranch = "branch"
	KindPull   = "pull"
	KindCommit = "commit"
)

// The states of a pull request's link.
const (
	PullDraft  = "draft"
	PullOpen   = "open"
	PullMerged = "merged"
	PullClosed = "closed"
)

// Service is the only thing that reads or writes the github_ tables.
type Service struct {
	pool *pgxpool.Pool
}

// NewService returns a Service over pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// Link ties a ticket to one branch, pull request or commit.
type Link struct {
	TicketID   string
	Repo       string
	Kind       string
	Ref        string // branch name, pull request number, or sha
	Title      string
	URL        string
	State      *string // a pull request's; nil for the others
	HeadSHA    string
	OccurredAt time.Time
}

// Event is one occurrence that may move a ticket.
type Event struct {
	ID         string
	TicketID   string
	Key        string
	Trigger    Trigger
	Repo       string
	Closing    bool // the text said it finishes the ticket
	URL        string
	OccurredAt time.Time
}

// cursor is how far a feed was read; read is false when it never was.
func (s *Service) cursor(ctx context.Context, repo, feed string) (at string, read bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT cursor FROM github_feed WHERE repo = $1 AND feed = $2`, repo, feed).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("github: read cursor: %w", err)
	}

	return at, true, nil
}

// since is when a feed was first read; false when it never was.
func (s *Service) since(ctx context.Context, repo, feed string) (at time.Time, read bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT first_read_at FROM github_feed WHERE repo = $1 AND feed = $2`, repo, feed).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("github: read first read: %w", err)
	}

	return at, true, nil
}

// setCursor is written last, once everything up to it is stored: a crash before it reads
// the same items again, and every other write here is safe to repeat.
func (s *Service) setCursor(ctx context.Context, repo, feed, at string) error {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO github_feed (repo, feed, cursor) VALUES ($1, $2, $3)
		 ON CONFLICT (repo, feed) DO UPDATE SET cursor = excluded.cursor, updated_at = now()`,
		repo, feed, at); err != nil {
		return fmt.Errorf("github: write cursor: %w", err)
	}

	return nil
}

// saveLink inserts a link or brings it up to date. An older report never replaces a newer
// one. False when nothing changed.
func (s *Service) saveLink(ctx context.Context, l Link) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO github_link AS g (ticket_id, repo, kind, ref, title, url, state, head_sha, occurred_at)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT ON CONSTRAINT github_link_once DO UPDATE
		    SET title = excluded.title, url = excluded.url, state = excluded.state,
		        head_sha = excluded.head_sha, occurred_at = excluded.occurred_at
		  WHERE g.occurred_at <= excluded.occurred_at
		    AND (g.title, g.url, g.state, g.head_sha)
		        IS DISTINCT FROM (excluded.title, excluded.url, excluded.state, excluded.head_sha)`,
		l.TicketID, l.Repo, l.Kind, l.Ref, l.Title, l.URL, l.State, l.HeadSHA, l.OccurredAt)
	if err != nil {
		return false, fmt.Errorf("github: write link: %w", err)
	}

	return tag.RowsAffected() > 0, nil
}

// addEvent records an occurrence once. quiet stores it as already handled: it happened
// before the repository was followed.
func (s *Service) addEvent(ctx context.Context, e Event, quiet bool) error {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO github_event (ticket_id, key, trigger, repo, closing, url, occurred_at, handled_at)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, CASE WHEN $8 THEN now() END)
		 ON CONFLICT ON CONSTRAINT github_event_once DO NOTHING`,
		e.TicketID, e.Key, e.Trigger, e.Repo, e.Closing, e.URL, e.OccurredAt, quiet); err != nil {
		return fmt.Errorf("github: write event: %w", err)
	}

	return nil
}

// saveRun stores a run's newest state. False when nothing changed.
func (s *Service) saveRun(ctx context.Context, repo string, r Run) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO github_run AS g (repo, run_id, attempt, workflow, head_sha, status, conclusion, url, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), $8, $9, $10)
		 ON CONFLICT (repo, run_id) DO UPDATE
		    SET attempt = excluded.attempt, workflow = excluded.workflow, status = excluded.status,
		        conclusion = excluded.conclusion, url = excluded.url, updated_at = excluded.updated_at
		  WHERE g.updated_at <= excluded.updated_at
		    AND (g.attempt, g.status, g.conclusion) IS DISTINCT FROM (excluded.attempt, excluded.status, excluded.conclusion)`,
		repo, r.ID, r.Attempt, r.Workflow, r.HeadSHA, r.Status, r.Conclusion, r.URL, r.CreatedAt, r.UpdatedAt)
	if err != nil {
		return false, fmt.Errorf("github: write run: %w", err)
	}

	return tag.RowsAffected() > 0, nil
}

// runsOf is every run on a commit, by id.
func (s *Service) runsOf(ctx context.Context, repo, sha string) ([]Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT run_id, attempt, workflow, head_sha, status, coalesce(conclusion, ''), url, created_at, updated_at
		   FROM github_run WHERE repo = $1 AND head_sha = $2 ORDER BY run_id`, repo, sha)
	if err != nil {
		return nil, fmt.Errorf("github: read runs: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Run, error) {
		var r Run
		return r, row.Scan(&r.ID, &r.Attempt, &r.Workflow, &r.HeadSHA, &r.Status, &r.Conclusion, &r.URL, &r.CreatedAt, &r.UpdatedAt)
	})
	if err != nil {
		return nil, fmt.Errorf("github: read runs: %w", err)
	}

	return out, nil
}

// ticketsAt is every ticket with a link whose newest commit is sha.
func (s *Service) ticketsAt(ctx context.Context, repo, sha string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ticket_id::text FROM github_link WHERE repo = $1 AND head_sha = $2 ORDER BY 1`, repo, sha)
	if err != nil {
		return nil, fmt.Errorf("github: read links: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("github: read links: %w", err)
	}

	return out, nil
}

// running reports whether a run started since is still going, on a commit a ticket names.
func (s *Service) running(ctx context.Context, since time.Time) (bool, error) {
	var yes bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM github_run r
		                  JOIN github_link l ON l.repo = r.repo AND l.head_sha = r.head_sha
		                 WHERE r.status <> 'completed' AND r.created_at > $1)`, since).Scan(&yes); err != nil {
		return false, fmt.Errorf("github: read running: %w", err)
	}

	return yes, nil
}
