/*
╔═ identifier.go ═══════════════════════════════════════════════════════════════════════
║  ticket · finding one by what a person calls it
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Service.ByIdentifier    method
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/github  →  "LBE-84" in a branch, a pull request or a commit
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package ticket

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ByIdentifier is the live ticket a caller knows as "MMA-12", in any letter case, and
// ErrNotFound when they can see none.
//
// A project's key is unique within a workspace, not across them. An account whose teams
// span two workspaces can therefore see two tickets of one name. That is ErrNotFound too:
// the caller here is a machine, and it must not act on a guess.
func (s *Service) ByIdentifier(ctx context.Context, accountID, identifier string) (Ticket, error) {
	key, digits, ok := strings.Cut(strings.ToUpper(identifier), "-")
	number, err := strconv.ParseInt(digits, 10, 32)
	if !ok || err != nil {
		return Ticket{}, ErrNotFound
	}

	rows, err := s.pool.Query(ctx,
		expand(`SELECT `+columns+` FROM ticket t
		          JOIN project pi ON pi.id = t.project_id
		         WHERE pi.key = $1 AND t.number = $2 AND `+liveOnly+` AND `+callerCanReach+`
		         LIMIT 2`, "$3"),
		key, number, accountID)
	if err != nil {
		return Ticket{}, fmt.Errorf("ticket: by identifier: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Ticket, error) {
		var t Ticket
		return t, row.Scan(t.dest()...)
	})
	if err != nil {
		return Ticket{}, fmt.Errorf("ticket: by identifier: %w", err)
	}
	if len(found) != 1 {
		return Ticket{}, ErrNotFound
	}

	return found[0], nil
}
