/*
╔═ membership.go ═══════════════════════════════════════════════════════════════════════
║  account · writing team_member, the one table that says who may see a team
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Team roles             const
║      AddTeamMember          func
║      TeamRole               func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/team  →  creating a team (owner) · joining by invite code (member)
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package account

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The three roles of 0021's CHECK. Only the invite code reads them: an owner or admin may
// read and replace it, a member may not. Every role reads and writes the team's work.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// TxQuerier is the part of a transaction these functions need. They take the caller's
// transaction, never the pool, so a membership is written in the same unit as the thing
// that grants it - a team and its owner, a code lookup and the join.
type TxQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

/*
┌─ account ───────────────────────────────────────
│  makes the account a member of the team, unless it is one
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      q            TxQuerier       the caller's transaction
│      teamID       string
│      accountID    string
│      role         string          RoleOwner · RoleAdmin · RoleMember
├─ out ───────────────────────────────────────────
│      string                       the role the account now holds
│      bool                         true when this call added the row
│      error
├─ example ───────────────────────────────────────
│      already an admin, asked for member  →  "admin", false
*/

// An existing membership is never changed: joining a team you are already in by code
// keeps your role. Changing roles is not something this release does (ADR 0009).
func AddTeamMember(ctx context.Context, q TxQuerier, teamID, accountID, role string) (string, bool, error) {
	var (
		held  string
		added bool
	)

	err := q.QueryRow(ctx,
		`WITH ins AS (
		     INSERT INTO team_member (team_id, account_id, role)
		     VALUES ($1::uuid, $2::uuid, $3)
		     ON CONFLICT (team_id, account_id) DO NOTHING
		     RETURNING role)
		 SELECT role, true FROM ins
		 UNION ALL
		 SELECT role, false FROM team_member
		  WHERE team_id = $1::uuid AND account_id = $2::uuid AND NOT EXISTS (SELECT 1 FROM ins)`,
		teamID, accountID, role,
	).Scan(&held, &added)
	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent join of the same pair committed between this statement's snapshot
		// and its insert: the conflict saw the row, the snapshot did not. Read it now.
		held, err = TeamRole(ctx, q, teamID, accountID)
		if err == nil && held == "" {
			err = errors.New("membership vanished")
		}
	}
	if err != nil {
		return "", false, fmt.Errorf("account: add team member: %w", err)
	}

	return held, added, nil
}

// TeamRole is the account's role on the team, or "" when it is not a member.
func TeamRole(ctx context.Context, q TxQuerier, teamID, accountID string) (string, error) {
	var role string

	err := q.QueryRow(ctx,
		`SELECT role FROM team_member WHERE team_id = $1::uuid AND account_id = $2::uuid`,
		teamID, accountID,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("account: team role: %w", err)
	}

	return role, nil
}
