package api

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/coder/websocket"
)

// LBE-61. A project says which board it has on every read and in its events, not only in
// the answer to its creation.

func (f feed) getProject(t *testing.T, id string) projectBody {
	t.Helper()

	rec := call(t, f.mux, http.MethodGet, V1+"/projects/"+id, nil, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("get project: status %d - %.300s", rec.Code, rec.Body)
	}
	var p projectBody
	decode(t, rec, &p)

	return p
}

func wantEventBoard(t *testing.T, c *websocket.Conn, kind, boardID string, columns int) {
	t.Helper()

	ev := readEvent(t, c)
	cols, _ := ev.Project["columns"].([]any)
	if ev.Type != kind || ev.Project["board_id"] != boardID || len(cols) != columns {
		t.Errorf("event %s with project %+v, want %s with board %s and %d columns", ev.Type, ev.Project, kind, boardID, columns)
	}
}

func TestAProjectReportsItsBoardOnEveryRead(t *testing.T) {
	f := newFeed(t)

	rec := call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": f.project.TeamID, "name": "Member Mobile App"}, f.willC)
	var made projectBody
	decode(t, rec, &made)
	if made.BoardID == nil || len(made.Columns) != 3 {
		t.Fatalf("setup: created %+v, want a board with 3 columns", made)
	}
	rec = call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": f.project.TeamID, "name": "Bare", "bare": true}, f.willC)
	var bare projectBody
	decode(t, rec, &bare)

	if got := f.getProject(t, made.ID); !reflect.DeepEqual(got, made) {
		t.Errorf("GET %+v, want what the create answered, %+v", got, made)
	}
	if got := f.getProject(t, bare.ID); got.BoardID != nil || got.Columns == nil || len(got.Columns) != 0 {
		t.Errorf("GET of a bare project %+v, want board_id null and columns []", got)
	}

	rec = call(t, f.mux, http.MethodPost, V1+"/projects/list", map[string]any{"limit": 200}, f.willC)
	var page pageWire[projectBody]
	decode(t, rec, &page)
	listed := map[string]projectBody{}
	for _, p := range page.Items {
		listed[p.ID] = p
	}
	if !reflect.DeepEqual(listed[made.ID], made) {
		t.Errorf("listed %+v, want %+v", listed[made.ID], made)
	}
	if core := listed[f.project.ID]; core.BoardID == nil || *core.BoardID != f.boards(t)[0].ID {
		t.Errorf("listed %+v, want its own board", core)
	}
	if got := listed[bare.ID]; got.BoardID != nil || got.Columns == nil || len(got.Columns) != 0 {
		t.Errorf("listed bare project %+v, want board_id null and columns []", got)
	}

	sarah := f.open(t, f.cookie(f.sarahC))
	rec = call(t, f.mux, http.MethodPut, V1+"/projects/"+made.ID, map[string]any{"name": "Core"}, f.willC)
	var put projectBody
	decode(t, rec, &put)
	if put.BoardID == nil || *put.BoardID != *made.BoardID || !reflect.DeepEqual(put.Columns, made.Columns) {
		t.Errorf("PUT %+v, want the board of %+v", put, made)
	}
	wantEventBoard(t, sarah, "project.updated", *made.BoardID, 3)

	if rec := call(t, f.mux, http.MethodDelete, V1+"/projects/"+made.ID, nil, f.willC); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d - %.300s", rec.Code, rec.Body)
	}
	wantEventBoard(t, sarah, "project.deleted", *made.BoardID, 3)
}

// The columns are the board's as it is now, and a project with several boards names the
// oldest: the seeded one until it is deleted, then the next.
func TestAProjectReportsItsOldestBoardAsItIsNow(t *testing.T) {
	f := newFeed(t)
	statuses := f.team(t).Statuses
	first := f.boards(t)[0]
	second := f.newBoard(t, "Second")

	// The first column takes no status, the second both of theirs, in the order sent.
	for i, ids := range [][]string{{}, {statuses[1].ID, statuses[0].ID}} {
		path := V1 + "/boards/" + first.ID + "/columns/" + first.Columns[i].ID + "/statuses"
		if rec := call(t, f.mux, http.MethodPut, path, map[string]any{"status_ids": ids}, f.willC); rec.Code != http.StatusOK {
			t.Fatalf("set statuses: status %d - %.300s", rec.Code, rec.Body)
		}
	}

	got := f.getProject(t, f.project.ID)
	if got.BoardID == nil || *got.BoardID != first.ID || len(got.Columns) != 3 {
		t.Fatalf("project %+v, want board %s with 3 columns", got, first.ID)
	}
	for i, want := range []string{"", statuses[1].ID, statuses[2].ID} {
		if c := got.Columns[i]; c.ID != first.Columns[i].ID || c.StatusID != want {
			t.Errorf("column %d = %+v, want %s holding %q", i, c, first.Columns[i].ID, want)
		}
	}

	for _, step := range []struct{ remove, left string }{{first.ID, second.ID}, {second.ID, ""}} {
		if rec := call(t, f.mux, http.MethodDelete, V1+"/boards/"+step.remove, nil, f.willC); rec.Code != http.StatusNoContent {
			t.Fatalf("delete board: status %d - %.300s", rec.Code, rec.Body)
		}
		if got := f.getProject(t, f.project.ID); strOrEmpty(got.BoardID) != step.left {
			t.Errorf("after deleting %s the project says %q, want %q", step.remove, strOrEmpty(got.BoardID), step.left)
		}
	}
}
