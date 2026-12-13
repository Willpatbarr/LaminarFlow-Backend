/*
╔═ number.go ═══════════════════════════════════════════════════════════════════════════
║  ticket · the number in MMA-12
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      nextNumber    func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      CreateIdempotent  →  before the INSERT, in its transaction
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package ticket

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// nextNumber takes the next ticket number of a project from ticket_counter (0054), and
// is 0 when there is no such project.
//
// It must run in the transaction that inserts the ticket. The upsert's row lock is what
// keeps two simultaneous creates from sharing a number, and a create that does not
// commit - a refused insert, a replayed Idempotency-Key - gives its number back with
// everything else, so the sequence has gaps only where a transaction failed after this.
//
// It is taken before the insert has decided anything, and it is not scoped by the caller:
// it decides nothing about who may file a ticket. The insert that follows carries the
// membership predicate, and when that refuses, CreateIdempotent returns without
// committing and this is undone. A project that is not there is 0 rather than an error
// for the same reason - the insert is where that is explained.
//
// A project with no counter row has made no tickets: the row is written holding 2, and
// 1 is handed out.
func nextNumber(ctx context.Context, tx pgx.Tx, projectID string) (int, error) {
	var n int

	err := tx.QueryRow(ctx,
		`INSERT INTO ticket_counter AS c (project_id, next_number)
		 SELECT p.id, 2 FROM project p WHERE p.id = $1::uuid
		 ON CONFLICT (project_id) DO UPDATE SET next_number = c.next_number + 1
		 RETURNING c.next_number - 1`, projectID,
	).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("ticket: next number: %w", err)
	}

	return n, nil
}
