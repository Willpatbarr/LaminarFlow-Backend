package migrate

import (
	"context"
	"testing"
)

// 0058 (ADR 0009) on data made before it: every workspace member becomes a member of every
// team of that workspace with the workspace role, a team_member row that already exists
// keeps its role, a workspace with no owner gives its earliest member the owner role, and
// other workspaces are untouched. Down drops the invite code table and leaves memberships;
// Up runs again cleanly.
func TestTeamAccessMigrationOnExistingData(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)

	loaded, err := Load(realMigrations())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var before, upTo []Migration
	for _, m := range loaded {
		if m.Version < 58 {
			before = append(before, m)
		}
		if m.Version <= 58 {
			upTo = append(upTo, m)
		}
	}
	if len(upTo) != len(before)+1 {
		t.Fatalf("0058 not found among %d migrations", len(loaded))
	}
	if _, err := Up(ctx, pool, before); err != nil {
		t.Fatalf("up to 0057: %v", err)
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	join := func(ws, account, role, at string) {
		t.Helper()
		exec(`INSERT INTO workspace_member (workspace_id, account_id, role, created_at) VALUES ($1::uuid, $2::uuid, $3, $4::timestamptz)`,
			ws, account, role, at)
	}

	// Workspace one: an owner, an admin, two members; two teams. One member already has a
	// hand-made admin row on the first team, which must survive.
	one := newWorkspace(t, pool, "One")
	owner, admin := newAccount(t, pool, "owner@x.test"), newAccount(t, pool, "admin@x.test")
	member, special := newAccount(t, pool, "member@x.test"), newAccount(t, pool, "special@x.test")
	join(one, owner, "owner", "2026-01-01")
	join(one, admin, "admin", "2026-01-02")
	join(one, member, "member", "2026-01-03")
	join(one, special, "member", "2026-01-04")
	t1, t2 := newTeam(t, pool, one, "T1"), newTeam(t, pool, one, "T2")
	exec(`INSERT INTO team_member (team_id, account_id, role) VALUES ($1::uuid, $2::uuid, 'admin')`, t1, special)

	// Workspace two: no owner row. Its earliest member owns its team after the migration.
	two := newWorkspace(t, pool, "Two")
	early, late := newAccount(t, pool, "early@x.test"), newAccount(t, pool, "late@x.test")
	join(two, late, "member", "2026-03-01")
	join(two, early, "member", "2026-02-01")
	t3 := newTeam(t, pool, two, "T3")

	// A workspace with a member and no team, and a team in a workspace with nobody.
	three := newWorkspace(t, pool, "Three")
	join(three, newAccount(t, pool, "lonely@x.test"), "owner", "2026-01-01")
	empty := newTeam(t, pool, newWorkspace(t, pool, "Four"), "Nobody's")

	if _, err := Up(ctx, pool, upTo); err != nil {
		t.Fatalf("apply 0058: %v", err)
	}

	role := func(team, account string) string {
		t.Helper()
		var r string
		err := pool.QueryRow(ctx, `SELECT role FROM team_member WHERE team_id = $1::uuid AND account_id = $2::uuid`, team, account).Scan(&r)
		if err != nil {
			return ""
		}
		return r
	}
	for _, tc := range []struct {
		team, account, want, why string
	}{
		{t1, owner, "owner", "a workspace owner owns its teams"},
		{t2, owner, "owner", "a workspace owner owns its teams"},
		{t1, admin, "admin", "the role carries over"},
		{t2, member, "member", "the role carries over"},
		{t1, special, "admin", "an existing row is not overwritten"},
		{t2, special, "member", "an existing row elsewhere does not stop the backfill"},
		{t3, early, "owner", "no owner row: the earliest member owns the team"},
		{t3, late, "member", "no owner row: the others keep their role"},
		{t1, early, "", "nobody joins another workspace's team"},
		{t3, owner, "", "nobody joins another workspace's team"},
	} {
		if got := role(tc.team, tc.account); got != tc.want {
			t.Errorf("%s: role = %q, want %q", tc.why, got, tc.want)
		}
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM team_member WHERE team_id = $1::uuid`, empty).Scan(&n); err != nil || n != 0 {
		t.Errorf("a team in a workspace with no members got %d members (%v)", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM team_member`).Scan(&n); err != nil || n != 10 {
		t.Errorf("%d team_member rows, want 10 (4 + 4 + 2) (%v)", n, err)
	}
	if !tableExists(t, pool, "team_invite_code") {
		t.Fatal("0058 made no team_invite_code table")
	}
	exec(`INSERT INTO team_invite_code (team_id, code) VALUES ($1::uuid, 'ABCDE23456')`, t1)
	if _, err := pool.Exec(ctx, `INSERT INTO team_invite_code (team_id, code) VALUES ($1::uuid, 'abcde-2345')`, t2); err == nil {
		t.Error("a code outside the alphabet's shape was stored")
	}

	if _, err := Down(ctx, pool, upTo, 1); err != nil {
		t.Fatalf("down 0058: %v", err)
	}
	if tableExists(t, pool, "team_invite_code") {
		t.Error("Down left team_invite_code")
	}
	if got := role(t1, special); got != "admin" {
		t.Errorf("Down changed a membership: %q", got)
	}

	if _, err := Up(ctx, pool, upTo); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM team_member`).Scan(&n); err != nil || n != 10 {
		t.Errorf("a second Up made %d rows, want the same 10 (%v)", n, err)
	}
}
