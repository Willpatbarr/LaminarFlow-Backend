/*
╔═ members.go ══════════════════════════════════════════════════════════════════════════
║  account · who is in the caller's workspace
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Member            struct
║      MemberFields      filter.Schema
║      MemberParams      struct
║      MemberPage        struct
║      Service.Members   method
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  POST /api/v1/members/list
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package account

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/filter"
)

/*
┏━ Member ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  one person in the caller's workspace, as a picker or a byline needs them
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      AccountID      string
┃      DisplayName    string
┃      Email          string
┃      Role           string    owner, admin or member (workspace_member.role)
┃      JoinedAt       time.Time workspace_member.created_at
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Service.Members
*/

type Member struct {
	AccountID   string
	DisplayName string
	Email       string
	Role        string
	JoinedAt    time.Time
}

// MemberFields is the member filter vocabulary. Never password_hash: the column list in
// Members is fixed, and nothing here names it.
var MemberFields = filter.Schema{
	"display_name": {Expr: "a.display_name", Kind: filter.Text},
	"email":        {Expr: "a.email", Kind: filter.Text},
	"role":         {Expr: "wm.role", Kind: filter.Text},
	"created_at":   {Expr: "wm.created_at", Kind: filter.Time},

	// team narrows to the members of one team (ADR 0009): `{"field":"team","op":"eq",
	// "value":"<team id>"}`. The set is the person's teams that the caller is also in ($1
	// is always the caller in Members), so naming a team the caller is not in finds nobody.
	"team": {Expr: `ARRAY(SELECT x.team_id FROM team_member x
	                       WHERE x.account_id = a.id
	                         AND ` + InTeam("x.team_id", "$1") + `)`, Kind: filter.UUIDSet},
}

// MemberTiebreak completes every member ordering with the primary key.
const MemberTiebreak = "a.id"

// MemberDefaultSort is display name, ascending: what a picker wants.
var MemberDefaultSort = []filter.Order{{Field: "display_name"}, {Field: "email"}}

/*
┏━ MemberParams ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  what one page request asks for
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Filter    filter.Group     empty means everyone
┃      Sort      []filter.Order   empty means MemberDefaultSort
┃      Limit     int              0 means filter.DefaultLimit
┃      Cursor    string           "" means the first page
*/

type MemberParams struct {
	Filter filter.Group
	Sort   []filter.Order
	Limit  int
	Cursor string
}

// MemberPage is one page of members and how to ask for the next.
type MemberPage struct {
	Members    []Member
	NextCursor string
	HasMore    bool
}

/*
┌─ account ───────────────────────────────────────
│  one page of the people in the caller's workspace
├─ in ────────────────────────────────────────────
│      ctx          context.Context
│      accountID    string
│      p            MemberParams
├─ out ───────────────────────────────────────────
│      MemberPage
│      error        *filter.Error · filter.ErrCursorMismatch
├─ example ───────────────────────────────────────
│      workspace of 3  →  3 Members, by display name
*/

// Members scopes to the caller's workspace - WorkspaceOf, the answer `me` gives - and,
// since ADR 0009, to the people who share at least one team of it with the caller, plus
// the caller. Both before the filter is consulted, so no body can widen it. An account in
// no team sees itself alone. The `team` filter field narrows to one team.
//
// A ticket or comment may still carry the id of someone outside that set (an author who
// was never a teammate). Nothing here breaks on that: those bodies carry ids only, and a
// client that cannot resolve one shows it as unknown.
//
// The column list is fixed. password_hash is not selectable and not filterable.
func (s *Service) Members(ctx context.Context, accountID string, p MemberParams) (MemberPage, error) {
	plan, err := MemberFields.Plan(filter.Request(p), MemberTiebreak, MemberDefaultSort, 2)
	if err != nil {
		return MemberPage{}, err
	}

	args := append([]any{accountID}, plan.Args...)
	args = append(args, plan.Limit+1)

	query := `SELECT a.id::text, a.display_name, a.email, wm.role, wm.created_at, ` +
		strings.Join(plan.Keys, ", ") + `
	            FROM workspace_member wm
	            JOIN account a ON a.id = wm.account_id
	           WHERE wm.workspace_id = ` + WorkspaceOf("$1::uuid") + `
	             AND (a.id = $1::uuid OR ` + SharesTeam("a.id", "$1", "wm.workspace_id") + `)
	             AND (` + plan.Where + `) ` +
		plan.Order + ` LIMIT $` + strconv.Itoa(len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return MemberPage{}, fmt.Errorf("account: members: %w", err)
	}
	defer rows.Close()

	var (
		page MemberPage
		last []*string
	)

	for rows.Next() {
		var (
			m   Member
			key = make([]*string, len(plan.Keys))
		)

		dest := []any{&m.AccountID, &m.DisplayName, &m.Email, &m.Role, &m.JoinedAt}
		for i := range key {
			dest = append(dest, &key[i])
		}

		if err := rows.Scan(dest...); err != nil {
			return MemberPage{}, fmt.Errorf("account: members scan: %w", err)
		}

		if len(page.Members) == plan.Limit {
			page.HasMore = true
			break
		}

		page.Members = append(page.Members, m)
		last = key
	}
	if err := rows.Err(); err != nil {
		return MemberPage{}, fmt.Errorf("account: members rows: %w", err)
	}

	if page.HasMore {
		page.NextCursor = plan.Cursor(last)
	}

	return page, nil
}
