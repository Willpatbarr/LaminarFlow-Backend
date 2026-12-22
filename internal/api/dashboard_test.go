package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
)

const (
	pieceOne = "00000000-0000-4000-8000-000000000001"
	pieceTwo = "00000000-0000-4000-8000-000000000002"
)

// changed is POST /dashboard/changes, which must work, and which of the changes it skipped.
func (f feed) changed(t *testing.T, cookie string, changes ...map[string]any) (dashboardBody, []int) {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/dashboard/changes", map[string]any{"changes": changes}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("change dashboard: status %d - %.400s", rec.Code, rec.Body)
	}
	var out struct {
		Dashboard dashboardBody `json:"dashboard"`
		Skipped   []int         `json:"skipped"`
	}
	decode(t, rec, &out)

	return out.Dashboard, out.Skipped
}

func (f feed) dashboard(t *testing.T, cookie string) dashboardBody {
	t.Helper()

	rec := call(t, f.mux, http.MethodGet, V1+"/dashboard", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("get dashboard: status %d - %.300s", rec.Code, rec.Body)
	}
	var out dashboardBody
	decode(t, rec, &out)

	return out
}

func TestADashboardStartsEmptyAndIsItsOwnersAlone(t *testing.T) {
	f := newFeed(t)

	if d := f.dashboard(t, f.willC); d.Version != 0 || len(d.Projects) != 0 || d.Projects == nil || d.UpdatedAt != nil {
		t.Errorf("a new dashboard = %+v, want an empty version 0", d)
	}

	d, skipped := f.changed(t, f.willC,
		map[string]any{"do": "add_project", "project_id": f.project.ID, "hue": "blue", "symbol": "leaf.fill"},
		map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": map[string]any{"id": pieceOne, "kind": "count"}})
	if d.Version != 1 || len(skipped) != 0 || len(d.Projects) != 1 || len(d.Projects[0].Pieces) != 1 || d.Projects[0].Hue != "blue" {
		t.Errorf("changed = %+v, skipped %v", d, skipped)
	}

	if got := f.dashboard(t, f.willC); got.Version != 1 || got.UpdatedAt == nil {
		t.Errorf("read back = %+v", got)
	}
	// Sarah is in the same workspace and still has her own.
	if got := f.dashboard(t, f.sarahC); got.Version != 0 {
		t.Errorf("sarah sees version %d, want her own empty dashboard", got.Version)
	}

	if rec := call(t, f.mux, http.MethodGet, V1+"/dashboard", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credential: %d, want 401", rec.Code)
	}
}

// The app sends what it queued again when it did not hear the answer.
func TestSendingTheSameChangesAgainIsSafe(t *testing.T) {
	f := newFeed(t)
	changes := []map[string]any{
		{"do": "add_project", "project_id": f.project.ID},
		{"do": "add_piece", "project_id": f.project.ID, "piece": map[string]any{"id": pieceOne, "kind": "count"}},
		{"do": "set_project", "project_id": f.project.ID, "hue": "not a colour"},
		{"do": "add_piece", "project_id": f.project.ID, "piece": map[string]any{"id": pieceTwo, "kind": "list"}},
	}

	first, skipped := f.changed(t, f.willC, changes...)
	if len(skipped) != 1 || skipped[0] != 2 || len(first.Projects[0].Pieces) != 2 {
		t.Fatalf("first = %+v, skipped %v; a bad change must not hold up the one behind it", first, skipped)
	}

	again, skipped := f.changed(t, f.willC, changes...)
	if again.Version != first.Version || len(skipped) != 4 || len(again.Projects[0].Pieces) != 2 {
		t.Errorf("again = %+v, skipped %v; want nothing written", again, skipped)
	}
}

// The MCP tools refuse these; here the change that names one is skipped, and the rest are made.
func TestADashboardOnlyTakesWhatItsOwnerCanRead(t *testing.T) {
	f := newFeed(t)
	const nothing = "00000000-0000-4000-8000-00000000dead"

	// Carol's things are in another workspace.
	team := createTeam(t, f.mux, f.carolC, f.carol.WorkspaceID, "Elsewhere")
	hers := createProject(t, f.mux, f.carolC, team.ID, "Other")
	herTicket := f.createIn(t, f.carolC, hers.ID, "Hers")
	rec := call(t, f.mux, http.MethodPost, V1+"/milestones", map[string]any{"project_id": hers.ID, "name": "Hers"}, f.carolC)
	if rec.Code != http.StatusOK {
		t.Fatalf("create carol's milestone: %d - %.200s", rec.Code, rec.Body)
	}
	var herMilestone hParent
	decode(t, rec, &herMilestone)

	// Will can read this one, but it is not a milestone of the box's project.
	second := createProject(t, f.mux, f.willC, f.project.TeamID, "Second")
	rec = call(t, f.mux, http.MethodPost, V1+"/milestones", map[string]any{"project_id": second.ID, "name": "Not Core's"}, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("create the second project's milestone: %d - %.200s", rec.Code, rec.Body)
	}
	var otherMilestone hParent
	decode(t, rec, &otherMilestone)

	pin := func(typ, id string) map[string]any {
		return map[string]any{"id": pieceTwo, "kind": "pin", "pin": map[string]any{"type": typ, "id": id}}
	}
	bad := map[string]map[string]any{
		"unknown status":              {"id": pieceTwo, "kind": "count", "status_id": nothing},
		"another team's status":       {"id": pieceTwo, "kind": "list", "status_id": team.Statuses[0].ID},
		"unknown milestone":           {"id": pieceTwo, "kind": "milestone", "milestone_id": nothing},
		"another workspace milestone": {"id": pieceTwo, "kind": "progress", "milestone_id": herMilestone.ID},
		"another project's milestone": {"id": pieceTwo, "kind": "progress", "milestone_id": otherMilestone.ID},
		"another workspace ticket":    pin("ticket", herTicket.ID),
	}
	for _, typ := range []string{"ticket", "document", "folder", "epic", "sprint", "milestone", "view"} {
		bad["unknown "+typ+" pin"] = pin(typ, nothing)
	}

	// A project that cannot be read, and what is then said about its box.
	for name, id := range map[string]string{"unknown": nothing, "another workspace's": hers.ID} {
		d, skipped := f.changed(t, f.willC,
			map[string]any{"do": "add_project", "project_id": id},
			map[string]any{"do": "add_piece", "project_id": id, "piece": map[string]any{"id": pieceOne, "kind": "count"}})
		if d.Version != 0 || !slices.Equal(skipped, []int{0, 1}) {
			t.Errorf("%s project: %+v, skipped %v; want nothing stored", name, d, skipped)
		}
	}
	for name, piece := range bad {
		d, skipped := f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID, "pieces": []any{piece}})
		if d.Version != 0 || !slices.Equal(skipped, []int{0}) {
			t.Fatalf("add_project with %s: %+v, skipped %v; want nothing stored", name, d, skipped)
		}
	}

	// The good changes around a bad one are made, and skipped counts in what was sent.
	statuses, m, tk := f.team(t).Statuses, f.milestone(t, "Mine"), f.create(t, f.willC, "Mine")
	first := map[string]any{"id": pieceOne, "kind": "count", "status_id": strings.ToUpper(statuses[0].ID)}
	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": strings.ToUpper(f.project.ID)})
	for name, piece := range bad {
		instead := maps.Clone(piece)
		instead["id"] = pieceOne

		d, skipped := f.changed(t, f.willC,
			map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": piece},
			map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": first},
			map[string]any{"do": "set_piece", "piece": instead},
			map[string]any{"do": "set_project", "project_id": f.project.ID, "hue": "blue"})
		if !slices.Equal(skipped, []int{0, 2}) || len(d.Projects) != 1 || len(d.Projects[0].Pieces) != 1 || d.Projects[0].Hue != "blue" {
			t.Fatalf("%s: %+v, skipped %v; want 0 and 2 skipped", name, d, skipped)
		}
		if p := d.Projects[0].Pieces[0]; p.ID != pieceOne || p.StatusID == nil || *p.StatusID != statuses[0].ID {
			t.Errorf("%s: the piece left = %+v", name, p)
		}
		f.changed(t, f.willC, map[string]any{"do": "remove_piece", "piece_id": pieceOne})
	}

	if d, skipped := f.changed(t, f.willC,
		map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": first},
		map[string]any{"do": "set_piece", "piece": map[string]any{"id": pieceOne, "kind": "milestone", "milestone_id": m.ID}},
		map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": pin("ticket", tk.ID)},
	); len(skipped) != 0 || len(d.Projects[0].Pieces) != 2 {
		t.Errorf("what will can read: %+v, skipped %v", d, skipped)
	}
}

func TestChangesAtTheSameTimeAreAllKept(t *testing.T) {
	f := newFeed(t)
	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID})

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			id := strings.Replace(pieceOne, "0001", "001"+string(rune('0'+i)), 1)
			f.changed(t, f.willC, map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": map[string]any{"id": id, "kind": "count"}})
		})
	}
	wg.Wait()

	if d := f.dashboard(t, f.willC); d.Version != 9 || len(d.Projects[0].Pieces) != 8 {
		t.Errorf("version %d with %d pieces, want 9 with 8", d.Version, len(d.Projects[0].Pieces))
	}
}

func TestADashboardChangeIsAnnouncedToItsOwnerOnly(t *testing.T) {
	f := newFeed(t)
	will, sarah := f.open(t, f.cookie(f.willC)), f.open(t, f.cookie(f.sarahC))

	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID})
	// Nothing changed, so nothing is said.
	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID})
	f.create(t, f.willC, "after")

	ev := readEvent(t, will)
	if ev.Type != realtime.DashboardUpdated || ev.Version != 1 || ev.Dashboard["version"] != float64(1) {
		t.Errorf("will's first event = %+v, want dashboard.updated at version 1", ev)
	}
	if ev = readEvent(t, will); ev.Type != realtime.TicketCreated {
		t.Errorf("will's second event = %s, want the ticket", ev.Type)
	}
	if ev = readEvent(t, sarah); ev.Type != realtime.TicketCreated {
		t.Errorf("sarah's first event = %s; she must not be told about will's dashboard", ev.Type)
	}
}

type boxAnswer struct {
	Version int     `json:"version"`
	Project boxView `json:"project"`
}

func TestAnAgentSetsUpADashboard(t *testing.T) {
	f := newFeed(t)
	statuses := f.team(t).Statuses
	cs := f.agent(t, "ticket:read", "ticket:write")
	ws := f.open(t, f.cookie(f.willC))

	v2, v3 := f.milestone(t, "Version 2"), f.milestone(t, "Version 3")
	f.tk(t, "One", map[string]any{"status_id": statuses[0].ID, "milestone_id": v3.ID})
	f.tk(t, "Two", map[string]any{"status_id": statuses[0].ID})
	f.tk(t, "Three", map[string]any{"status_id": statuses[2].ID, "milestone_id": v2.ID})

	var got boxAnswer
	mcpOK(t, cs, "save_dashboard_project", map[string]any{"project_id": f.project.ID, "color": "Clay"}, &got)
	if got.Project.Project != "Core" || got.Project.Color != "clay" || got.Project.FreeCells != 8 {
		t.Fatalf("new box = %+v", got)
	}

	piece := func(args map[string]any) pieceView {
		t.Helper()

		args["project_id"] = f.project.ID
		mcpOK(t, cs, "save_dashboard_piece", args, &got)

		return got.Project.Pieces[len(got.Project.Pieces)-1]
	}

	if p := piece(map[string]any{"kind": "list", "status": strings.ToUpper(statuses[0].Name)}); *p.Count != 2 || len(p.Tickets) != 2 ||
		p.Tickets[0].Title != "One" || p.Tickets[0].Identifier == nil {
		t.Errorf("list piece = %+v", p)
	}
	count := piece(map[string]any{"kind": "count", "status": "none"})
	if *count.Count != 0 || count.Status != "No status" {
		t.Errorf("count piece = %+v", count)
	}
	// Version 2 is finished, so Version 3 is the one being worked on.
	if p := piece(map[string]any{"kind": "progress"}); !p.Current || p.Milestone != "Version 3" || *p.Left != 1 || *p.Total != 1 {
		t.Errorf("progress piece = %+v", p)
	}
	if p := piece(map[string]any{"kind": "pin", "pin_type": "milestone", "pin_id": v2.ID}); p.Pin.Title != "Version 2" {
		t.Errorf("pin = %+v", p.Pin)
	}

	text, isErr := mcpCall(t, cs, "save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "count", "status": "none"})
	if !isErr || errorCode(t, text) != CodeDashboardFull {
		t.Errorf("a ninth cell: %s, want %s", text, CodeDashboardFull)
	}

	mcpOK(t, cs, "save_dashboard_piece", map[string]any{"id": count.ID, "status_id": statuses[2].ID, "position": 1}, &got)
	if p := got.Project.Pieces[0]; p.ID != count.ID || *p.Count != 1 || p.Status != statuses[2].Name {
		t.Errorf("after changing and moving the count: %+v", got.Project.Pieces)
	}

	// The app, watching as the person, saw every one of them.
	for version := 1; version <= 6; version++ {
		ev := readEvent(t, ws)
		for ev.Type != realtime.DashboardUpdated {
			ev = readEvent(t, ws)
		}
		if ev.Version != version {
			t.Fatalf("dashboard event at version %d, want %d", ev.Version, version)
		}
	}
}

func TestAnAgentIsToldWhatItGotWrong(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")
	nothing := "00000000-0000-4000-8000-00000000dead"

	refused := func(tool string, args map[string]any, want string) {
		t.Helper()

		if text, isErr := mcpCall(t, cs, tool, args); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s %v: %s (isError %v), want %q", tool, args, text, isErr, want)
		}
	}

	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "progress"}, CodeDashboardProjectNotFound)
	refused("save_dashboard_project", map[string]any{"project_id": nothing}, CodeProjectNotFound)
	refused("save_dashboard_project", map[string]any{"project_id": "Core"}, "must be an id")
	refused("undo_dashboard", nil, CodeDashboardVersionNotFound)

	var got boxAnswer
	mcpOK(t, cs, "save_dashboard_project", map[string]any{"project_id": f.project.ID}, &got)

	refused("save_dashboard_project", map[string]any{"project_id": f.project.ID, "icon": "flying.saucer"}, "folder.fill")
	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "count"}, "status is required")
	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "count", "status": "Nearly"}, f.team(t).Statuses[0].Name)
	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "pin", "pin_type": "ticket", "pin_id": nothing}, CodeTicketNotFound)
	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "pin", "pin_type": "ticket", "pin_id": "COR-1"}, "must be an id")
	refused("save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "pin", "pin_type": "link", "link_url": "javascript:alert(1)"}, "http")
	refused("remove_dashboard_piece", map[string]any{"id": pieceOne}, CodeDashboardPieceNotFound)
	refused("remove_dashboard_project", map[string]any{"project_id": nothing}, CodeDashboardProjectNotFound)

	if d := f.dashboard(t, f.willC); d.Version != 1 {
		t.Errorf("version %d after refusals, want 1", d.Version)
	}

	// A read-only token sees the dashboard and cannot touch it.
	text, isErr := mcpCall(t, f.agent(t, "ticket:read"), "undo_dashboard", nil)
	if !isErr || errorCode(t, text) != CodeInsufficientScope {
		t.Errorf("read-only undo: %s", text)
	}
}

// The app adds a project between save_dashboard_project reading the dashboard and changing it.
func TestAnAgentAddsAProjectTheAppIsAdding(t *testing.T) {
	for name, tc := range map[string]struct {
		args           map[string]any
		version, place int
		color, icon    string
	}{
		"nothing else asked for": {map[string]any{}, 2, 2, "blue", "leaf.fill"},
		"a colour and a place":   {map[string]any{"color": "rust", "position": 1}, 3, 1, "rust", "leaf.fill"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			cs := f.agent(t, "ticket:read", "ticket:write")
			first := createProject(t, f.mux, f.willC, f.project.TeamID, "First")
			f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": first.ID})

			// Holding the dashboard's lock lines both changes up behind it, the app's in front.
			ctx := testCtx(t)
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dashboard:' || lower($1), 0))`, f.will.AccountID); err != nil {
				t.Fatal(err)
			}
			waiting := func(want int) {
				t.Helper()

				for n := 0; n < want; time.Sleep(5 * time.Millisecond) {
					if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
						AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
						t.Fatalf("waiting for %d changes to queue: %v", want, err)
					}
				}
			}

			var (
				wg    sync.WaitGroup
				text  string
				isErr bool
			)
			wg.Go(func() {
				f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID, "hue": "blue", "symbol": "leaf.fill"})
			})
			waiting(1)
			tc.args["project_id"] = f.project.ID
			wg.Go(func() { text, isErr = mcpCall(t, cs, "save_dashboard_project", tc.args) })
			waiting(2)
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()

			var got boxAnswer
			if isErr {
				t.Fatalf("save_dashboard_project: %s, want the box the app added", text)
			}
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			if p := got.Project; got.Version != tc.version || p.ProjectID != f.project.ID || p.Position != tc.place || p.Color != tc.color || p.Icon != tc.icon {
				t.Errorf("got %+v, want version %d with a %s box at %d", got, tc.version, tc.color, tc.place)
			}
			if d := f.dashboard(t, f.willC); d.Version != tc.version || len(d.Projects) != 2 {
				t.Errorf("dashboard = %+v, want both projects once at version %d", d, tc.version)
			}
		})
	}
}

func TestUndoPutsADashboardBack(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")

	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID})
	for _, id := range []string{pieceOne, pieceTwo} {
		f.changed(t, f.willC, map[string]any{"do": "add_piece", "project_id": f.project.ID, "piece": map[string]any{"id": id, "kind": "count"}})
	}

	var none map[string]any
	mcpOK(t, cs, "remove_dashboard_project", map[string]any{"project_id": f.project.ID}, &none)

	var got boardView
	mcpOK(t, cs, "undo_dashboard", nil, &got)
	if got.Version != 5 || len(got.Projects) != 1 || len(got.Projects[0].Pieces) != 2 {
		t.Errorf("undo of the removal = %+v", got)
	}
	mcpOK(t, cs, "undo_dashboard", map[string]any{"to_version": 2}, &got)
	if got.Version != 6 || len(got.Projects[0].Pieces) != 1 {
		t.Errorf("back to version 2 = %+v", got)
	}
	mcpOK(t, cs, "undo_dashboard", map[string]any{"to_version": 0}, &got)
	if len(got.Projects) != 0 {
		t.Errorf("back to the start = %+v", got)
	}

	if text, isErr := mcpCall(t, cs, "undo_dashboard", map[string]any{"to_version": 99}); !isErr || errorCode(t, text) != CodeDashboardVersionNotFound {
		t.Errorf("a version from the future: %s", text)
	}
}

// A pinned thing can be deleted; the dashboard says so and the rest still reads.
func TestADashboardOutlivesWhatItShows(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")
	tk := f.create(t, f.willC, "Pinned")
	m := f.milestone(t, "Going")

	var box boxAnswer
	mcpOK(t, cs, "save_dashboard_project", map[string]any{"project_id": f.project.ID}, &box)
	mcpOK(t, cs, "save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "pin", "pin_type": "ticket", "pin_id": tk.ID}, &box)
	mcpOK(t, cs, "save_dashboard_piece", map[string]any{"project_id": f.project.ID, "kind": "milestone", "milestone_id": m.ID}, &box)

	for _, path := range []string{"/tickets/" + tk.ID, "/milestones/" + m.ID} {
		if rec := call(t, f.mux, http.MethodDelete, V1+path, nil, f.willC); rec.Code >= 300 {
			t.Fatalf("delete %s: %d - %.200s", path, rec.Code, rec.Body)
		}
	}

	var got boardView
	mcpOK(t, cs, "get_dashboard", nil, &got)
	if p := got.Projects[0].Pieces; !p[0].Missing || !p[1].Missing {
		t.Errorf("pieces = %+v, want both missing", p)
	}
}
