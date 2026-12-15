/*
╔═ audience.go ═════════════════════════════════════════════════════════════════════════
║  account · which connected accounts may see what an event is about
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Scope              struct
║      Service.Audience   method
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  the change feed's per-event audience (ADR 0009)
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package account

import (
	"context"
	"fmt"
)

/*
┏━ Scope ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  what an event is about, as the ids that decide who may see it
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      TeamID       string    "" = not a condition
┃      ProjectID    string
┃      TicketID     string
┃      DocumentID   string
*/

// Scope is a conjunction: an account is in the audience when it may see every id that is
// set. The zero Scope matches nobody - an event whose subject cannot be named is delivered
// to no one (ADR 0009).
type Scope struct {
	TeamID     string
	ProjectID  string
	TicketID   string
	DocumentID string
}

// IsZero reports a Scope that names nothing.
func (s Scope) IsZero() bool {
	return s == Scope{}
}

/*
┌─ account ───────────────────────────────────────
│  the candidates that may see what the scope names
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      sc           Scope
│      candidates   []string    account ids with an open connection
├─ out ───────────────────────────────────────────
│      map[string]bool          the admitted ones
│      error
├─ example ───────────────────────────────────────
│      team T, candidates [a, b], only a in T  →  {a}
*/

// One statement however many candidates, so the change feed makes one lookup per event
// and not one per socket. It runs after the write committed, so it sees memberships as
// they are at send time: someone who joined a moment ago is admitted with no reconnect.
//
// The rules are the access fragments every read uses, so an event reaches exactly the
// people a list would show the row to.
func (s *Service) Audience(ctx context.Context, sc Scope, candidates []string) (map[string]bool, error) {
	if sc.IsZero() || len(candidates) == 0 {
		return nil, nil
	}

	rows, err := s.pool.Query(ctx,
		`SELECT c::text FROM unnest($1::text[]) AS u(c)
		  WHERE u.c ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
		    AND ($2::uuid IS NULL OR `+InTeam("$2::uuid", "u.c")+`)
		    AND ($3::uuid IS NULL OR `+InProjectTeam("$3::uuid", "u.c")+`)
		    AND ($4::uuid IS NULL OR `+CanSeeTicket("$4::uuid", "u.c")+`)
		    AND ($5::uuid IS NULL OR EXISTS (
		         SELECT 1 FROM document ad WHERE ad.id = $5::uuid AND `+CanSeeDocument("ad", "u.c")+`))`,
		candidates, nilIfBlank(sc.TeamID), nilIfBlank(sc.ProjectID), nilIfBlank(sc.TicketID),
		nilIfBlank(sc.DocumentID),
	)
	if err != nil {
		return nil, fmt.Errorf("account: audience: %w", err)
	}
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account: audience scan: %w", err)
		}
		out[id] = true
	}

	return out, rows.Err()
}

func nilIfBlank(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}
