package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/migrations"
)

// 0062 gives a column's statuses their own order, which starts as the one they were shown
// in: the team's.
func TestColumnStatusesStartInTheTeamsOrder(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	raw, err := migrations.FS.ReadFile("0062_team_columns.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(raw), "UPDATE board_column_status m")
	fill, _, ok := strings.Cut(rest, ";")
	if !ok {
		t.Fatal("0062 has no backfill")
	}

	team := newTeam(t, pool, newWorkspace(t, pool, "tc-ws"), "Team tc")
	one := func(q string, args ...any) (id string) {
		t.Helper()
		if err := pool.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	project := one(`INSERT INTO project (team_id, name) VALUES ($1::uuid, 'P') RETURNING id::text`, team)
	board := one(`INSERT INTO board (project_id, team_id, name) VALUES ($1::uuid, $2::uuid, 'B') RETURNING id::text`, project, team)
	column := one(`INSERT INTO board_column (board_id, team_id, name, position) VALUES ($1::uuid, $2::uuid, 'c', 1) RETURNING id::text`, board, team)
	for _, s := range []struct {
		name string
		at   int
	}{{"third", 30}, {"first", 10}, {"second", 20}} {
		one(`WITH s AS (INSERT INTO status (team_id, name, color, position, category) VALUES ($1::uuid, $2, 'blue', $3, 'done') RETURNING id)
		     INSERT INTO board_column_status (board_column_id, status_id, team_id) SELECT $4::uuid, s.id, $1::uuid FROM s RETURNING status_id::text`,
			team, s.name, s.at, column)
	}

	if _, err := pool.Exec(ctx, "UPDATE board_column_status m"+fill); err != nil {
		t.Fatal(err)
	}
	if got := one(`SELECT string_agg(s.name, ',' ORDER BY m.position) FROM board_column_status m JOIN status s ON s.id = m.status_id
	                WHERE m.board_column_id = $1::uuid`, column); got != "first,second,third" {
		t.Errorf("order = %s", got)
	}
}
