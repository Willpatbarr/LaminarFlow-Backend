package ticket

import (
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/sqlguard"
)

// The ticket table has one writer, and the scoping and archive predicates only hold
// because every statement goes through this package. A query written elsewhere would
// compile, run, and quietly return other workspaces' tickets - or archived ones.
//
// internal/search reads ticket to denormalise scope and title onto index rows. Reads
// are grantable; writes are not.
func TestNoTicketSQLOutsideThisPackage(t *testing.T) {
	sqlguard.Assert(t, sqlguard.Rule{
		Owner:  "ticket",
		Tables: []string{"ticket"},
		// internal/comment reads ticket to prove a comment's parent is live and in the caller's
		// workspace (LAM-99), inside the statement that writes the comment.
		// internal/attachment (LAM-90) reads ticket for the same reason (a file is only stored
		// against a live ticket in the caller's workspace).
		// internal/export reads these only to scope the caller's export to what the API lets
		// them read (LMRBE-57); it writes nothing.
		// internal/account reads ticket for the access fragments (ADR 0009): CanSeeTicket is
		// the ticket's team, which the change feed's audience asks once per ticket event.
		// internal/github reads ticket to list a team's rule log by its tickets.
		Readers: []string{"account", "attachment", "comment", "export", "github", "search"},
		// A comment needs a ticket to hang off; an index row needs one to describe;
		// and internal/account needs an assigned ticket to prove that deleting an
		// account leaves the work and drops only the name. Those fixtures are
		// setup, and routing them through Create would make every such test build a
		// membership graph to satisfy a predicate it is not testing. Production
		// code in these packages is still guarded.
		//
		// internal/api's tests store a ticket title from before LBE-75, which no service writes any more.
		Fixtures: []string{"account", "api", "document", "github", "migrate", "search"},
	})
}

// ticket_document (LAM-111) is the link between a ticket and a document. internal/ticket owns
// it, though the row names a document too: a link is written against a ticket's reach and
// listed from the ticket's side, and internal/document gets the tickets of a document through
// Service.LinkedTickets rather than SQL of its own. Nobody else reads or writes it.
func TestNoTicketDocumentSQLOutsideThisPackage(t *testing.T) {
	sqlguard.Assert(t, sqlguard.Rule{
		Owner:  "ticket",
		Tables: []string{"ticket_document"},
	})
}

// ticket_counter (0054) is where a ticket's number comes from. Only nextNumber touches it,
// inside the transaction that inserts the ticket; a second writer would be a second source
// of numbers.
func TestNoTicketCounterSQLOutsideThisPackage(t *testing.T) {
	sqlguard.Assert(t, sqlguard.Rule{
		Owner:  "ticket",
		Tables: []string{"ticket_counter"},
	})
}
