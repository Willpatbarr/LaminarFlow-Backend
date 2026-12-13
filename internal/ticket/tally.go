/*
╔═ tally.go ════════════════════════════════════════════════════════════════════════════
║  ticket · how many live tickets a project has, by status and milestone
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Tally    struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  the MCP dashboard tools
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package ticket

import (
	"context"
	"fmt"
)

// Tally is one group of a project's live tickets: those with this status and this
// milestone, either of which may be none.
type Tally struct {
	StatusID    *string
	MilestoneID *string
	Count       int
}

// Tally counts a project's live tickets in one query, where List would page through them
// all. Empty for a project that has none, and for one out of the caller's reach.
func (s *Service) Tally(ctx context.Context, accountID, projectID string) ([]Tally, error) {
	rows, err := s.pool.Query(ctx, expand(
		`SELECT t.status_id::text, t.milestone_id::text, count(*)
		   FROM ticket t
		  WHERE t.project_id = $1::uuid AND `+liveOnly+` AND `+callerCanReach+`
		  GROUP BY t.status_id, t.milestone_id`, "$2"), projectID, accountID)
	if err != nil {
		return nil, fmt.Errorf("ticket: tally: %w", err)
	}
	defer rows.Close()

	var out []Tally
	for rows.Next() {
		var t Tally
		if err := rows.Scan(&t.StatusID, &t.MilestoneID, &t.Count); err != nil {
			return nil, fmt.Errorf("ticket: tally scan: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ticket: tally rows: %w", err)
	}

	return out, nil
}
