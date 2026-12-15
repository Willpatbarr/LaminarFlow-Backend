/*
╔═ invite.go ═══════════════════════════════════════════════════════════════════════════
║  team · invite codes: read, replace, join
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      ErrNotTeamAdmin           error
║      ErrInviteCodeNotFound     error
║      InviteCodeLength          const
║      FormatInviteCode          func
║      NormalizeInviteCode       func
║      Service.InviteCode        method
║      Service.ReplaceInviteCode method
║      Service.Join              method
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  GET /api/v1/teams/{id}/invite-code
║                       POST /api/v1/teams/{id}/invite-code/replace
║                       POST /api/v1/teams/join
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package team

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"

	"github.com/jackc/pgx/v5"
)

// ADR 0009. One current code per team (team_invite_code, 0058). An owner or admin reads
// it and can replace it; the replaced code stops working in the statement that replaces
// it. Anyone signed in who has the code joins the team as a member.
//
// The code is a secret that grants a team. It is never logged, and it leaves this package
// only as the return value of InviteCode and ReplaceInviteCode: no team body, event,
// activity entry or export carries it.

// ErrNotTeamAdmin is a member of the team asking for its code: they may see the team, so
// saying the team exists reveals nothing, but only an owner or admin may hold its code.
var ErrNotTeamAdmin = errors.New("team: only an owner or admin may see or replace the invite code")

// ErrInviteCodeNotFound is every code that does not join a team: malformed, replaced and
// never issued are one answer, so a guess learns nothing about which.
var ErrInviteCodeNotFound = errors.New("team: no team has that invite code")

// InviteCodeLength is the number of significant characters. Shown as two groups of five.
const InviteCodeLength = 10

// inviteAlphabet has no look-alikes: no 0 or O, no 1, I or L. 31 symbols, so a code is
// about 49.5 bits - far past what the per-account throttle lets anyone try.
const inviteAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// newInviteCode draws InviteCodeLength symbols from crypto/rand, uniformly (rand.Int is
// rejection-sampled, so there is no modulo bias).
func newInviteCode() (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(inviteAlphabet)))

	for range InviteCodeLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("team: invite code randomness: %w", err)
		}
		b.WriteByte(inviteAlphabet[n.Int64()])
	}

	return b.String(), nil
}

// FormatInviteCode is the stored code as people see it: ABCDE-FGHJK.
func FormatInviteCode(code string) string {
	if len(code) != InviteCodeLength {
		return code
	}

	return code[:5] + "-" + code[5:]
}

// NormalizeInviteCode turns what a person typed into the stored form: any case, with any
// spaces and dashes. ok is false for anything that cannot be a code, which a caller
// answers exactly as it answers an unknown one.
func NormalizeInviteCode(in string) (code string, ok bool) {
	var b strings.Builder

	for _, r := range strings.ToUpper(in) {
		switch {
		case r == '-' || r == ' ' || r == '\t':
			continue
		case r < 128 && strings.IndexByte(inviteAlphabet, byte(r)) >= 0:
			b.WriteRune(r)
		default:
			return "", false
		}
		if b.Len() > InviteCodeLength {
			return "", false
		}
	}

	if b.Len() != InviteCodeLength {
		return "", false
	}

	return b.String(), true
}

// adminRole proves the caller may hold the team's code, inside tx: ErrNotFound for a
// non-member (the team's existence is not theirs to learn), ErrNotTeamAdmin for a member.
func adminRole(ctx context.Context, tx pgx.Tx, accountID, teamID string) error {
	role, err := account.TeamRole(ctx, tx, teamID, accountID)
	if err != nil {
		return err
	}

	switch role {
	case "":
		return ErrNotFound
	case account.RoleOwner, account.RoleAdmin:
		return nil
	default:
		return ErrNotTeamAdmin
	}
}

/*
┌─ team ──────────────────────────────────────────
│  the team's current invite code, made on first ask
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string        an owner or admin of the team
│      teamID       string
├─ out ───────────────────────────────────────────
│      string                     stored form, ungrouped
│      error                      ErrNotFound · ErrNotTeamAdmin
*/

// Codes are made lazily (0058 explains why): the first owner or admin to ask makes the
// team's code, and everyone after reads the same one.
func (s *Service) InviteCode(ctx context.Context, accountID, teamID string) (string, error) {
	return s.inviteCode(ctx, accountID, teamID, false)
}

/*
┌─ team ──────────────────────────────────────────
│  a new invite code for the team; the old one stops working
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string        an owner or admin of the team
│      teamID       string
├─ out ───────────────────────────────────────────
│      string                     the new code, stored form
│      error                      ErrNotFound · ErrNotTeamAdmin
*/

func (s *Service) ReplaceInviteCode(ctx context.Context, accountID, teamID string) (string, error) {
	return s.inviteCode(ctx, accountID, teamID, true)
}

func (s *Service) inviteCode(ctx context.Context, accountID, teamID string, replace bool) (string, error) {
	if !uuidShape(teamID) {
		return "", ErrNotFound
	}

	// A fresh code colliding with another team's is a one in 10^14 event; retrying a few
	// times turns it from an error into nothing.
	for attempt := 0; ; attempt++ {
		code, err := s.writeInviteCode(ctx, accountID, teamID, replace)
		if isUniqueViolation(err) && attempt < 3 {
			continue
		}

		return code, err
	}
}

func (s *Service) writeInviteCode(ctx context.Context, accountID, teamID string, replace bool) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("team: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := adminRole(ctx, tx, accountID, teamID); err != nil {
		return "", err
	}

	fresh, err := newInviteCode()
	if err != nil {
		return "", err
	}

	// Replace overwrites; a read inserts only when there is no code yet and otherwise
	// returns the one there (the no-op update is what makes RETURNING see it).
	conflict := `DO UPDATE SET code = team_invite_code.code`
	if replace {
		conflict = `DO UPDATE SET code = EXCLUDED.code, created_by = EXCLUDED.created_by, created_at = now()`
	}

	var code string
	err = tx.QueryRow(ctx,
		`INSERT INTO team_invite_code (team_id, code, created_by)
		 VALUES ($1::uuid, $2, $3::uuid)
		 ON CONFLICT (team_id) `+conflict+`
		 RETURNING code`,
		teamID, fresh, accountID,
	).Scan(&code)
	if err != nil {
		if isUniqueViolation(err) {
			return "", err
		}
		return "", fmt.Errorf("team: write invite code: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("team: commit: %w", err)
	}

	return code, nil
}

/*
┌─ team ──────────────────────────────────────────
│  joins the caller to the team whose code this is
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      typed        string        as the person entered it
├─ out ───────────────────────────────────────────
│      Team                       with statuses and MyRole
│      bool                       true when this call made the membership
│      error                      ErrInviteCodeNotFound
├─ example ───────────────────────────────────────
│      "abcde fghjk", already an admin  →  the team, admin, false
*/

// Joining as a member, or succeeding unchanged when already in the team (an owner who
// types their own team's code stays owner). The lookup and the insert share a
// transaction and the code row is locked FOR SHARE, so a replace that commits first makes
// this an unknown code, and one that commits after cannot undo a join already made.
func (s *Service) Join(ctx context.Context, accountID, typed string) (Team, bool, error) {
	code, ok := NormalizeInviteCode(typed)
	if !ok {
		return Team{}, false, ErrInviteCodeNotFound
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Team{}, false, fmt.Errorf("team: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var teamID string
	err = tx.QueryRow(ctx,
		`SELECT team_id::text FROM team_invite_code WHERE code = $1 FOR SHARE`, code,
	).Scan(&teamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Team{}, false, ErrInviteCodeNotFound
	}
	if err != nil {
		return Team{}, false, fmt.Errorf("team: find invite code: %w", err)
	}

	_, added, err := account.AddTeamMember(ctx, tx, teamID, accountID, account.RoleMember)
	if err != nil {
		return Team{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Team{}, false, fmt.Errorf("team: commit: %w", err)
	}

	t, err := s.Get(ctx, accountID, teamID)
	if err != nil {
		return Team{}, false, err
	}

	return t, added, nil
}

// uuidShape is a cheap check that an id can be cast to uuid, so a malformed path id is
// not-found rather than a 22P02 from Postgres.
func uuidShape(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
				return false
			}
		}
	}

	return true
}
