/*
╔═ rule.go ═════════════════════════════════════════════════════════════════════════════
║  github · what a team wants GitHub activity to do
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Automation           struct
║      Rule                 struct
║      Service.Automation   method
║      Service.Save         method
║      InvalidRule          error
║      ErrTeamNotFound      error
║      ErrStale             error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  GET · PUT /api/v1/teams/{id}/github-rules
║      automate      →  deciding what an event does
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"

	"github.com/jackc/pgx/v5"
)

// The team's switch.
const (
	ModeOff  = "off"
	ModeTest = "test" // decide and write it down, move nothing
	ModeLive = "live"
)

// Where a ticket must be for a rule to move it.
const (
	FromAny     = "any"
	FromEarlier = "earlier" // a status before the target in the team's order, or none
	FromListed  = "listed"
)

// MaxRules is the most rules a team may have.
const MaxRules = 50

var (
	// ErrTeamNotFound: no such team, or not one of the caller's.
	ErrTeamNotFound = errors.New("github: team not found")

	// ErrStale: the rules were saved by someone else since the version the caller read.
	ErrStale = errors.New("github: the rules have changed")
)

// InvalidRule is a rule Save refuses. Index is its place in the list.
type InvalidRule struct {
	Index  int
	Field  string
	Reason string
}

func (e *InvalidRule) Error() string {
	return fmt.Sprintf("github: rule %d: %s %s", e.Index, e.Field, e.Reason)
}

// Rule is one "when this happens, move the ticket there". The first rule in the list that
// fits an event is the one that acts.
type Rule struct {
	Trigger     Trigger
	From        string   // FromAny, FromEarlier or FromListed
	FromIDs     []string // FromListed only
	ClosingOnly bool     // only when the text says it finishes the ticket: "Fixes LBE-84"
	Repo        string   // only in this repository; empty for any
	ToID        *string  // nil when the status was deleted
	Enabled     bool
}

// Problem says why a rule cannot act, or "" when it can.
func (r Rule) Problem() string {
	switch {
	case !known(r.Trigger):
		return "This version of LaminarFlow does not know this trigger."
	case r.ToID == nil:
		return "The status it moves tickets to is missing. Choose another."
	case r.From == FromListed && len(r.FromIDs) == 0:
		return "None of the statuses it moves tickets from are left. Choose at least one."
	}

	return ""
}

// Automation is a team's switch and rules. Version 0 has never been saved: its rules are
// suggestions worked out from the team's statuses, in test mode.
type Automation struct {
	Mode    string
	Version int
	Rules   []Rule
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// status is what this package reads of a team's statuses, in the team's order.
type status struct {
	ID, Name, Category string
	Position           int
}

func statuses(ctx context.Context, q querier, teamID string) ([]status, error) {
	rows, err := q.Query(ctx,
		`SELECT id::text, name, category, position FROM status WHERE team_id = $1::uuid ORDER BY position, name, id`, teamID)
	if err != nil {
		return nil, fmt.Errorf("github: read statuses: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (status, error) {
		var s status
		return s, row.Scan(&s.ID, &s.Name, &s.Category, &s.Position)
	})
	if err != nil {
		return nil, fmt.Errorf("github: read statuses: %w", err)
	}

	return out, nil
}

func reach(ctx context.Context, q querier, accountID, teamID string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT `+account.InTeam("$1::uuid", "$2::uuid"), teamID, accountID).Scan(&ok); err != nil {
		return fmt.Errorf("github: reach: %w", err)
	}
	if !ok {
		return ErrTeamNotFound
	}

	return nil
}

// Automation reads a team's rules.
func (s *Service) Automation(ctx context.Context, accountID, teamID string) (Automation, error) {
	if err := reach(ctx, s.pool, accountID, teamID); err != nil {
		return Automation{}, err
	}
	has, err := statuses(ctx, s.pool, teamID)
	if err != nil {
		return Automation{}, err
	}

	return load(ctx, s.pool, teamID, has)
}

func load(ctx context.Context, q querier, teamID string, has []status) (Automation, error) {
	a := Automation{Rules: []Rule{}}
	err := q.QueryRow(ctx, `SELECT mode, version FROM github_automation WHERE team_id = $1::uuid`, teamID).Scan(&a.Mode, &a.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Automation{Mode: ModeTest, Rules: suggest(has)}, nil
	}
	if err != nil {
		return Automation{}, fmt.Errorf("github: read automation: %w", err)
	}

	rows, err := q.Query(ctx,
		`SELECT r.trigger, r.from_mode,
		        ARRAY(SELECT f.status_id::text FROM github_rule_from f JOIN status st ON st.id = f.status_id
		               WHERE f.rule_id = r.id ORDER BY st.position, st.name, st.id),
		        r.closing_only, coalesce(r.repo, ''), r.to_status_id::text, r.enabled
		   FROM github_rule r WHERE r.team_id = $1::uuid ORDER BY r.position`, teamID)
	if err != nil {
		return Automation{}, fmt.Errorf("github: read rules: %w", err)
	}
	a.Rules, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Rule, error) {
		var r Rule
		return r, row.Scan(&r.Trigger, &r.From, &r.FromIDs, &r.ClosingOnly, &r.Repo, &r.ToID, &r.Enabled)
	})
	if err != nil {
		return Automation{}, fmt.Errorf("github: read rules: %w", err)
	}

	return a, nil
}

/*
┌─ github ────────────────────────────────────────
│  replaces a team's switch and rules
├─ in ────────────────────────────────────────────
│      a          Automation    Version is the one the caller read
├─ out ───────────────────────────────────────────
│      Automation               as stored, Version + 1
│      error                    ErrTeamNotFound · ErrStale · *InvalidRule
*/

// Save takes the whole list: order is meaning (the first that fits acts), so adding,
// removing and reordering are one operation. A rule that cannot act is stored all the same
// (see Problem), or a deleted status would block every other edit until it was dealt with.
func (s *Service) Save(ctx context.Context, accountID, teamID string, a Automation) (Automation, error) {
	var out Automation
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := reach(ctx, tx, accountID, teamID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('github_rule:' || lower($1), 0))`, teamID); err != nil {
			return fmt.Errorf("github: lock rules: %w", err)
		}
		has, err := statuses(ctx, tx, teamID)
		if err != nil {
			return err
		}
		cur, err := load(ctx, tx, teamID, has)
		if err != nil {
			return err
		}
		if cur.Version != a.Version {
			return ErrStale
		}
		for i, r := range a.Rules {
			if err := check(i, r, has); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO github_automation (team_id, mode, version) VALUES ($1::uuid, $2, $3)
			 ON CONFLICT (team_id) DO UPDATE SET mode = excluded.mode, version = excluded.version, updated_at = now()`,
			teamID, a.Mode, a.Version+1); err != nil {
			return fmt.Errorf("github: write automation: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM github_rule WHERE team_id = $1::uuid`, teamID); err != nil {
			return fmt.Errorf("github: clear rules: %w", err)
		}
		for i, r := range a.Rules {
			from := r.FromIDs
			if r.From != FromListed {
				from = nil
			}
			if _, err := tx.Exec(ctx,
				`WITH made AS (
				     INSERT INTO github_rule (team_id, position, trigger, from_mode, closing_only, repo, to_status_id, enabled)
				     VALUES ($1::uuid, $2, $3, $4, $5, nullif($6, ''), $7::uuid, $8) RETURNING id)
				 INSERT INTO github_rule_from (rule_id, status_id)
				 SELECT DISTINCT made.id, f.id::uuid FROM made, unnest($9::text[]) AS f(id)`,
				teamID, i, r.Trigger, r.From, r.ClosingOnly, r.Repo, r.ToID, r.Enabled, from); err != nil {
				return fmt.Errorf("github: write rule: %w", err)
			}
		}

		out, err = load(ctx, tx, teamID, has)

		return err
	})

	return out, err
}

func check(i int, r Rule, has []status) error {
	ours := func(id string) bool {
		return slices.ContainsFunc(has, func(s status) bool { return strings.EqualFold(s.ID, id) })
	}

	if !known(r.Trigger) {
		return &InvalidRule{Index: i, Field: "trigger", Reason: "is not one of the triggers listed"}
	}
	if r.ToID != nil && !ours(*r.ToID) {
		return &InvalidRule{Index: i, Field: "to_status_id", Reason: "is not a status of this team"}
	}
	for _, id := range r.FromIDs {
		if !ours(id) {
			return &InvalidRule{Index: i, Field: "from_status_ids", Reason: "has a status that is not this team's"}
		}
	}

	return nil
}

func known(t Trigger) bool {
	for _, one := range Triggers {
		if one.Name == t {
			return true
		}
	}

	return false
}

// suggest is a starting point for a team that has saved nothing. It guesses from status
// names and categories, which is why it only ever runs in test mode and is replaced by
// whatever the team saves. A rule with no status to use is left out.
func suggest(has []status) []Rule {
	pick := func(category string, names ...string) *string {
		for _, name := range names {
			for _, s := range has {
				if s.Category == category && strings.Contains(strings.ToLower(s.Name), name) {
					return &s.ID
				}
			}
		}

		return nil
	}
	first := func(category string) *string { return pick(category, "") }
	or := func(a, b *string) *string {
		if a != nil {
			return a
		}
		return b
	}

	waiting := []string{}
	for _, s := range has {
		if s.Category == "not_started" {
			waiting = append(waiting, s.ID)
		}
	}
	doing := or(pick("in_progress", "progress", "doing"), first("in_progress"))
	review := pick("in_progress", "review")
	done := or(pick("done", "merged", "done"), first("done"))
	approved := or(or(pick("in_progress", "ready", "approved"), pick("done", "ready", "approved")), done)

	rules := []Rule{}
	add := func(r Rule) {
		if r.Problem() == "" {
			rules = append(rules, r)
		}
	}
	add(Rule{Trigger: BranchPushed, From: FromListed, FromIDs: waiting, ToID: doing, Enabled: true})
	add(Rule{Trigger: PullRequestOpened, From: FromEarlier, ToID: review, Enabled: true})
	add(Rule{Trigger: PullRequestApproved, From: FromEarlier, ToID: approved, Enabled: true})
	add(Rule{Trigger: PullRequestMerged, From: FromEarlier, ToID: done, Enabled: true})
	// Any commit that names the ticket, not only "Fixes LBE-84": a team that lands work in
	// parts turns ClosingOnly on.
	add(Rule{Trigger: Landed, From: FromEarlier, ToID: done, Enabled: true})
	if review != nil {
		add(Rule{Trigger: CIFailed, From: FromListed, FromIDs: []string{*review}, ToID: doing, Enabled: false})
	}

	return rules
}
