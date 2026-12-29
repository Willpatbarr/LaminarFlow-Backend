package api

import (
	"net/http"
	"slices"
	"testing"
)

type teamColumnWire struct {
	ID        *string  `json:"id"`
	Name      string   `json:"name"`
	IsVisible bool     `json:"is_visible"`
	StatusIDs []string `json:"status_ids"`
}

type teamColumnsWire struct {
	Version int              `json:"version"`
	Columns []teamColumnWire `json:"columns"`
	Boards  int              `json:"boards"`
	Differ  int              `json:"differ"`
}

func (f feed) teamColumns(t *testing.T) teamColumnsWire {
	t.Helper()
	rec := call(t, f.mux, http.MethodGet, V1+"/teams/"+f.project.TeamID+"/board-columns", nil, f.sarahC)
	if rec.Code != http.StatusOK {
		t.Fatalf("get columns: %d %.300s", rec.Code, rec.Body)
	}
	var out teamColumnsWire
	decode(t, rec, &out)

	return out
}

func (f feed) saveTeamColumns(t *testing.T, version int, columns []teamColumnWire) (int, []byte, teamColumnsWire) {
	t.Helper()
	rec := call(t, f.mux, http.MethodPut, V1+"/teams/"+f.project.TeamID+"/board-columns", map[string]any{"version": version, "columns": columns}, f.willC)
	var out teamColumnsWire
	if rec.Code == http.StatusOK {
		decode(t, rec, &out)
	}

	return rec.Code, rec.Body.Bytes(), out
}

// alike fails unless every board of the project shows exactly these columns.
func (f feed) alike(t *testing.T, want []teamColumnWire) {
	t.Helper()
	for _, b := range f.boards(t) {
		if len(b.Columns) != len(want) {
			t.Fatalf("board %s has %+v, want %+v", b.Name, b.Columns, want)
		}
		for i, c := range b.Columns {
			if c.Name != want[i].Name || c.IsVisible != want[i].IsVisible || !slices.Equal(c.StatusIDs, want[i].StatusIDs) {
				t.Errorf("board %s column %d = %+v, want %+v", b.Name, i, c, want[i])
			}
		}
	}
}

func TestATeamsColumnsReachEveryBoard(t *testing.T) {
	f := newFeed(t)
	st := f.team(t).Statuses
	todo, doing, done := st[0].ID, st[1].ID, st[2].ID
	second := f.newBoard(t, "Second")
	if rec := call(t, f.mux, http.MethodDelete, V1+"/boards/"+second.ID+"/columns/"+second.Columns[0].ID, nil, f.willC); rec.Code/100 != 2 {
		t.Fatalf("delete column: %d", rec.Code)
	}

	// Never saved: the oldest board's columns, and the second board is not like it.
	start := f.teamColumns(t)
	if start.Version != 0 || start.Boards != 2 || start.Differ != 1 || len(start.Columns) != len(st) || start.Columns[0].ID != nil {
		t.Fatalf("before any save: %+v", start)
	}
	was := f.boards(t)[0]

	// Two statuses in one column, not in the team's order, and a column hidden.
	columns := []teamColumnWire{
		{Name: st[1].Name, IsVisible: true, StatusIDs: []string{done, doing}},
		{Name: st[0].Name, IsVisible: false, StatusIDs: []string{todo}},
		{Name: "Later", IsVisible: true, StatusIDs: []string{}},
	}
	sarah := f.open(t, f.cookie(f.sarahC))
	code, raw, saved := f.saveTeamColumns(t, 0, columns)
	if code != http.StatusOK || saved.Version != 1 || saved.Differ != 0 || saved.Columns[0].ID == nil {
		t.Fatalf("save: %d %.300s", code, raw)
	}
	f.alike(t, columns)
	// The team's statuses take the order of the columns: two of the three moved, and are told of first.
	for _, want := range []string{"status.updated", "status.updated", "board.updated", "board.updated"} {
		if ev := readEvent(t, sarah); ev.Type != want {
			t.Errorf("event %s, want %s", ev.Type, want)
		}
	}
	if now := f.team(t).Statuses; now[0].ID != done || now[1].ID != doing || now[2].ID != todo {
		t.Errorf("the team's order is %+v, want done, doing, todo", now)
	}
	// A board's column keeps its id: found by name the first time, and by its link after.
	now := f.boards(t)[0]
	if now.Columns[0].ID != was.Columns[1].ID || now.Columns[1].ID != was.Columns[0].ID {
		t.Errorf("column ids changed: %+v, was %+v", now.Columns, was.Columns)
	}
	saved.Columns[0].Name = "Renamed"
	slices.Reverse(saved.Columns)
	code, raw, again := f.saveTeamColumns(t, 1, saved.Columns)
	if code != http.StatusOK || again.Version != 2 {
		t.Fatalf("save again: %d %.300s", code, raw)
	}
	f.alike(t, saved.Columns)
	if b := f.boards(t)[0]; b.Columns[2].ID != now.Columns[0].ID {
		t.Errorf("a renamed, moved column got a new id")
	}

	// A new project, and a new board, start with them.
	made := createProject(t, f.mux, f.willC, f.project.TeamID, "Another")
	g := f
	g.project = made
	g.alike(t, saved.Columns)
	f.newBoard(t, "Third")
	f.alike(t, saved.Columns)
}

// A column edited on one board is edited on all of them, whichever call did it.
func TestABoardOfATeamThatSharesColumnsChangesThemAll(t *testing.T) {
	f := newFeed(t)
	st := f.team(t).Statuses
	f.newBoard(t, "Second")
	_, _, saved := f.saveTeamColumns(t, 0, f.teamColumns(t).Columns)
	b := f.boards(t)[1]
	path := V1 + "/boards/" + b.ID + "/columns"
	do := func(method, path string, body any) {
		t.Helper()
		if rec := call(t, f.mux, method, path, body, f.willC); rec.Code/100 != 2 {
			t.Fatalf("%s %s: %d %.300s", method, path, rec.Code, rec.Body)
		}
		c := f.teamColumns(t)
		if c.Version <= saved.Version || c.Differ != 0 {
			t.Errorf("%s %s: version %d after %d, %d boards differ", method, path, c.Version, saved.Version, c.Differ)
		}
		saved = c
		f.alike(t, c.Columns)
	}

	do(http.MethodPut, path+"/"+b.Columns[0].ID, map[string]any{"name": "Renamed", "is_visible": false})
	do(http.MethodPost, path, map[string]any{"name": "Extra"})
	do(http.MethodPut, path+"/"+b.Columns[1].ID+"/statuses", map[string]any{"status_ids": []string{}})
	do(http.MethodPut, path+"/"+b.Columns[2].ID+"/statuses", map[string]any{"status_ids": []string{st[2].ID, st[1].ID}})
	if got := saved.Columns[2].StatusIDs; !slices.Equal(got, []string{st[2].ID, st[1].ID}) {
		t.Errorf("statuses %v, want them in the order sent", got)
	}
	order := []string{}
	for _, c := range f.board(t, b.ID).Columns {
		order = append(order, c.ID)
	}
	slices.Reverse(order)
	do(http.MethodPost, path+"/reorder", map[string]any{"column_ids": order})
	do(http.MethodDelete, path+"/"+b.Columns[1].ID, nil)
	if len(saved.Columns) != len(st) || saved.Columns[0].Name != "Extra" {
		t.Errorf("columns after it all: %+v", saved.Columns)
	}

	// A new status joins the same column on every board: the first that is not hidden.
	for _, body := range []map[string]any{
		{"name": "Checking", "color": "blue", "category": "in_progress"},
		{"name": "Someday", "color": "blue", "category": "not_started"},
	} {
		do(http.MethodPost, f.statusPath(""), body)
		if n := len(saved.Columns); n != len(st) {
			t.Errorf("%d columns after a status was added, want %d", n, len(st))
		}
	}
	// Deleting one takes it off them all.
	if rec := call(t, f.mux, http.MethodDelete, f.statusPath("/"+st[2].ID), nil, f.willC); rec.Code/100 != 2 {
		t.Fatalf("delete status: %d %.300s", rec.Code, rec.Body)
	}
	c := f.teamColumns(t)
	if c.Differ != 0 {
		t.Errorf("%d boards differ after a status was deleted", c.Differ)
	}
	for _, one := range c.Columns {
		if slices.Contains(one.StatusIDs, st[2].ID) {
			t.Errorf("the deleted status is still in %s", one.Name)
		}
	}
}

func TestSavingATeamsColumnsRefusesWhatItCannotStore(t *testing.T) {
	f := newFeed(t)
	st := f.team(t).Statuses[0].ID
	unknown := randomUUID()
	one := func(c teamColumnWire) []teamColumnWire {
		return []teamColumnWire{{Name: "a", StatusIDs: []string{st}}, c}
	}

	for name, c := range map[string]struct {
		column         teamColumnWire
		code, location string
	}{
		"a blank name":        {teamColumnWire{Name: "  ", StatusIDs: []string{}}, "unprocessable_entity", "body.columns[1].name"},
		"an unknown column":   {teamColumnWire{ID: &unknown, Name: "b", StatusIDs: []string{}}, "column_not_found", "body.columns[1].id"},
		"an unknown status":   {teamColumnWire{Name: "b", StatusIDs: []string{unknown}}, "status_not_found", "body.columns[1].status_ids[0]"},
		"a status used twice": {teamColumnWire{Name: "b", StatusIDs: []string{st}}, "status_already_mapped", "body.columns[1].status_ids[0]"},
	} {
		t.Run(name, func(t *testing.T) {
			code, raw, _ := f.saveTeamColumns(t, 0, one(c.column))
			wantProblem(t, code, raw, http.StatusUnprocessableEntity, c.code, c.location)
		})
	}
	if c := f.teamColumns(t); c.Version != 0 {
		t.Fatalf("a refused save was stored: %+v", c)
	}

	if code, raw, _ := f.saveTeamColumns(t, 0, one(teamColumnWire{Name: "b", StatusIDs: []string{}})); code != http.StatusOK {
		t.Fatalf("save: %d %.300s", code, raw)
	}
	code, raw, _ := f.saveTeamColumns(t, 1, []teamColumnWire{})
	wantProblem(t, code, raw, http.StatusUnprocessableEntity, "unprocessable_entity", "body.columns")
	code, raw, _ = f.saveTeamColumns(t, 0, nil)
	if code != http.StatusUnprocessableEntity { // null is not a list
		t.Errorf("null columns: %d %.200s", code, raw)
	}
	code, raw, _ = f.saveTeamColumns(t, 0, []teamColumnWire{})
	wantProblem(t, code, raw, http.StatusConflict, CodeTeamColumnsConflict, "")
}

// A status is always in a column: one a save leaves out, and a deleted column's, go in the
// first that is not hidden.
func TestAStatusIsNeverLeftWithoutAColumn(t *testing.T) {
	f := newFeed(t)
	st := f.team(t).Statuses
	todo, doing, done := st[0].ID, st[1].ID, st[2].ID

	// On a board that shares nothing yet, too.
	b := f.boards(t)[0]
	if rec := call(t, f.mux, http.MethodDelete, V1+"/boards/"+b.ID+"/columns/"+b.Columns[2].ID, nil, f.willC); rec.Code/100 != 2 {
		t.Fatalf("delete column: %d %.300s", rec.Code, rec.Body)
	}
	if c := f.boards(t)[0].Columns; !slices.Equal(c[0].StatusIDs, []string{todo, done}) {
		t.Errorf("the first column has %v, want its own status and the deleted column's", c[0].StatusIDs)
	}

	code, raw, saved := f.saveTeamColumns(t, 0, []teamColumnWire{
		{Name: "Hidden", IsVisible: false, StatusIDs: []string{}},
		{Name: "Shown", IsVisible: true, StatusIDs: []string{doing}},
	})
	if code != http.StatusOK {
		t.Fatalf("save: %d %.300s", code, raw)
	}
	if got := saved.Columns[1].StatusIDs; !slices.Equal(got, []string{doing, todo, done}) {
		t.Errorf("the first shown column has %v, want every status", got)
	}
	f.alike(t, saved.Columns)

	// The last shown column goes: a hidden one is better than none.
	shown := f.boards(t)[0].Columns[1].ID
	if rec := call(t, f.mux, http.MethodDelete, V1+"/boards/"+b.ID+"/columns/"+shown, nil, f.willC); rec.Code/100 != 2 {
		t.Fatalf("delete column: %d %.300s", rec.Code, rec.Body)
	}
	if c := f.teamColumns(t); c.Differ != 0 || !slices.Equal(c.Columns[0].StatusIDs, []string{doing, todo, done}) {
		t.Errorf("after the last shown column went: %+v", c)
	}
}
