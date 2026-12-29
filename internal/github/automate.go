/*
╔═ automate.go ═════════════════════════════════════════════════════════════════════════
║  github · acting on what happened, by the team's rules
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Announcer      interface
║      Decision       struct
║      LogEntry       struct
║      Service.Log    method
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      Poll          →  automate, after the feeds
║      internal/api  →  GET /api/v1/teams/{id}/github-log
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"

	"github.com/jackc/pgx/v5"
)

// What became of an event.
const (
	Moved     = "moved"
	WouldMove = "would_move" // test mode
	NotMoved  = "not_moved"
)

// viaLabel is what the activity log shows an automatic move was made through.
const viaLabel = "GitHub"

// batch bounds the events one poll acts on. The rest wait for the next.
const batch = 500

// Announcer tells connected clients what polling changed. internal/api has it, because the
// shape of an event is the shape of a response.
type Announcer interface {
	// TicketMoved follows a committed move. renumbered are the other tickets it shifted.
	TicketMoved(ctx context.Context, accountID string, t ticket.Ticket, renumbered []ticket.Ticket)

	// GitHubUpdated follows a change to a ticket's links or their CI.
	GitHubUpdated(ctx context.Context, accountID string, t ticket.Ticket)
}

// Decision is what the rules say about one event. Reason is for a person, and says why not
// when To is nil.
type Decision struct {
	To     *status
	Reason string
}

// decide finds the first rule that fits. When none does, the reason is the last near miss:
// a rule for this trigger that something else ruled out.
func decide(rules []Rule, e Event, current *string, has []status) Decision {
	find := func(id string) *status {
		for i := range has {
			if has[i].ID == id {
				return &has[i]
			}
		}
		return nil
	}

	var at *status
	if current != nil {
		at = find(*current)
	}

	out := Decision{Reason: "No rule is on for this."}
	for _, r := range rules {
		if r.Trigger != e.Trigger || !r.Enabled || (r.Repo != "" && !strings.EqualFold(r.Repo, e.Repo)) {
			continue
		}
		if p := r.Problem(); p != "" {
			out.Reason = "The rule needs attention. " + p
			continue
		}
		if r.ClosingOnly && !e.Closing {
			out.Reason = "It names the ticket but does not say it finishes it, as in \"Fixes LBE-84\"."
			continue
		}

		to := find(*r.ToID)
		if to == nil {
			continue
		}
		if at != nil && at.ID == to.ID {
			return Decision{Reason: "The ticket was already there."}
		}
		switch r.From {
		case FromEarlier:
			if at != nil && at.Position >= to.Position {
				out.Reason = "The ticket was already past that status."
				continue
			}
		case FromListed:
			if at == nil || !slices.Contains(r.FromIDs, at.ID) {
				out.Reason = "The ticket was not in a status the rule moves from."
				continue
			}
		}

		return Decision{To: to}
	}

	return out
}

// automate acts on every event not yet handled, oldest first, so a pull request that opened
// and merged between two polls passes through both.
func (p *Poller) automate(ctx context.Context, me string) error {
	events, err := p.store.pending(ctx)
	if err != nil {
		return err
	}
	for _, e := range events {
		if err := p.act(ctx, me, e); err != nil {
			return err
		}
	}

	return nil
}

func (p *Poller) act(ctx context.Context, me string, e Event) error {
	t, err := p.tickets.Get(ctx, me, e.TicketID)
	if errors.Is(err, ticket.ErrNotFound) {
		return p.store.finish(ctx, e.ID, NotMoved, "The ticket was archived, or is out of reach.", nil, nil)
	}
	if err != nil {
		return err
	}

	a, has, err := p.store.automationOf(ctx, t.ProjectID)
	if err != nil {
		return err
	}

	var from *string
	for _, s := range has {
		if t.StatusID != nil && s.ID == *t.StatusID {
			from = &s.Name
		}
	}
	if a.Mode == ModeOff {
		return p.store.finish(ctx, e.ID, NotMoved, "GitHub rules are off for this team.", from, nil)
	}

	d := decide(a.Rules, e, t.StatusID, has)
	if d.To == nil {
		return p.store.finish(ctx, e.ID, NotMoved, d.Reason, from, nil)
	}
	if a.Mode != ModeLive {
		return p.store.finish(ctx, e.ID, WouldMove, "", from, &d.To.Name)
	}

	// Conditional on the version the decision was made from: if someone moved the ticket in
	// between, the event stays pending and is decided again on the next poll.
	moved, renumbered, err := p.tickets.Move(auth.WithVia(ctx, viaLabel), me,
		ticket.MoveParams{ID: t.ID, StatusID: d.To.ID, IfVersion: &t.Version})
	var conflict *ticket.Conflict
	if errors.As(err, &conflict) || errors.Is(err, ticket.ErrNotFound) || errors.Is(err, ticket.ErrStatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.announce != nil {
		p.announce.TicketMoved(ctx, me, moved, renumbered)
	}

	return p.store.finish(ctx, e.ID, Moved, "", from, &d.To.Name)
}

func (s *Service) pending(ctx context.Context) ([]Event, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, ticket_id::text, key, trigger, repo, closing, url, occurred_at
		   FROM github_event WHERE handled_at IS NULL ORDER BY occurred_at, created_at, key LIMIT $1`, batch)
	if err != nil {
		return nil, fmt.Errorf("github: read events: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var e Event
		return e, row.Scan(&e.ID, &e.TicketID, &e.Key, &e.Trigger, &e.Repo, &e.Closing, &e.URL, &e.OccurredAt)
	})
	if err != nil {
		return nil, fmt.Errorf("github: read events: %w", err)
	}

	return out, nil
}

func (s *Service) finish(ctx context.Context, eventID, outcome, reason string, from, to *string) error {
	if _, err := s.pool.Exec(ctx,
		`UPDATE github_event
		    SET handled_at = now(), outcome = $2, reason = nullif($3, ''), from_status = $4, to_status = $5
		  WHERE id = $1::uuid`, eventID, outcome, reason, from, to); err != nil {
		return fmt.Errorf("github: write outcome: %w", err)
	}

	return nil
}

// automationOf is the rules of the team that owns a project. The caller has already shown
// that the account can reach a ticket in it.
func (s *Service) automationOf(ctx context.Context, projectID string) (Automation, []status, error) {
	var teamID string
	if err := s.pool.QueryRow(ctx, `SELECT team_id::text FROM project WHERE id = $1::uuid`, projectID).Scan(&teamID); err != nil {
		return Automation{}, nil, fmt.Errorf("github: team of project: %w", err)
	}
	has, err := statuses(ctx, s.pool, teamID)
	if err != nil {
		return Automation{}, nil, err
	}
	a, err := load(ctx, s.pool, teamID, has)

	return a, has, err
}

// LogEntry is one event and what became of it.
type LogEntry struct {
	ID         string
	TicketID   string
	Identifier *string
	Trigger    Trigger
	Repo       string
	URL        string
	Outcome    string
	Reason     *string
	From       *string
	To         *string
	OccurredAt time.Time
	HandledAt  time.Time
}

// Log is a team's newest events that have been decided, newest first.
func (s *Service) Log(ctx context.Context, accountID, teamID string, limit int) ([]LogEntry, error) {
	if err := reach(ctx, s.pool, accountID, teamID); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT e.id::text, t.id::text, p.key || '-' || t.number, e.trigger, e.repo, e.url,
		        e.outcome, e.reason, e.from_status, e.to_status, e.occurred_at, e.handled_at
		   FROM github_event e
		   JOIN ticket t ON t.id = e.ticket_id
		   JOIN project p ON p.id = t.project_id
		  WHERE p.team_id = $1::uuid AND e.outcome IS NOT NULL AND `+account.InTeam("p.team_id", "$2::uuid")+`
		  ORDER BY e.handled_at DESC, e.occurred_at DESC, e.id LIMIT $3`, teamID, accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("github: read log: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (LogEntry, error) {
		var e LogEntry
		return e, row.Scan(&e.ID, &e.TicketID, &e.Identifier, &e.Trigger, &e.Repo, &e.URL,
			&e.Outcome, &e.Reason, &e.From, &e.To, &e.OccurredAt, &e.HandledAt)
	})
	if err != nil {
		return nil, fmt.Errorf("github: read log: %w", err)
	}

	return out, nil
}
