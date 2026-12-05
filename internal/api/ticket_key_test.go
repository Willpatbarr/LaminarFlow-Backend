package api

import (
	"net/http"
	"strings"
	"testing"
)

// 0054: a project has a key, a ticket has a number, and together they are the id a
// person says out loud.

type keyedProjectWire struct {
	ID  string  `json:"id"`
	Key *string `json:"key"`
}

type numberedTicketWire struct {
	ID         string  `json:"id"`
	Number     *int    `json:"number"`
	Identifier *string `json:"identifier"`
}

func newKeyedProject(t *testing.T, f feed, body map[string]any) keyedProjectWire {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/projects", body, f.willC)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create project %v: status %d - %.300s", body, rec.Code, rec.Body)
	}
	var out keyedProjectWire
	decode(t, rec, &out)
	if out.Key == nil {
		t.Fatalf("project %v came back with no key", body)
	}

	return out
}

func TestAProjectKeyIsChosenFromItsNameAndIsUniqueInTheWorkspace(t *testing.T) {
	f := newFeed(t)

	// newFeed's own project is "Core".
	rec := call(t, f.mux, http.MethodGet, V1+"/projects/"+f.project.ID, nil, f.willC)
	var core keyedProjectWire
	decode(t, rec, &core)
	if core.Key == nil || *core.Key != "COR" {
		t.Fatalf("Core's key is %v, want COR", core.Key)
	}

	// A second team of the same workspace: the key is unique across teams, which is the
	// half the database's UNIQUE (team_id, key) does not hold.
	other := createTeam(t, f.mux, f.willC, f.will.WorkspaceID, "Growth")

	if got := newKeyedProject(t, f, map[string]any{"team_id": other.ID, "name": "Core"}); *got.Key != "CORA" {
		t.Errorf("a second Core is %s, want CORA", *got.Key)
	}
	if got := newKeyedProject(t, f, map[string]any{"team_id": other.ID, "name": "Member Mobile App"}); *got.Key != "MMA" {
		t.Errorf("Member Mobile App is %s, want MMA", *got.Key)
	}
	if got := newKeyedProject(t, f, map[string]any{"team_id": other.ID, "name": "QA"}); *got.Key != "QAX" {
		t.Errorf("QA is %s, want QAX", *got.Key)
	}
	if got := newKeyedProject(t, f, map[string]any{"team_id": other.ID, "name": "Anything", "key": "WEB"}); *got.Key != "WEB" {
		t.Errorf("a given key came back as %s, want WEB", *got.Key)
	}

	rec = call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": other.ID, "name": "Clash", "key": "COR"}, f.willC)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), CodeProjectKeyTaken) {
		t.Errorf("a taken key: status %d - %.200s, want 409 %s", rec.Code, rec.Body, CodeProjectKeyTaken)
	}
	for _, key := range []string{"AB", "ABCDEF", "abc", "AB1"} {
		rec := call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": other.ID, "name": "Bad", "key": key}, f.willC)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("key %q: status %d, want 422", key, rec.Code)
		}
	}
}

func TestAProjectKeyCanBeChangedButNotToATakenOne(t *testing.T) {
	f := newFeed(t)
	path := V1 + "/projects/" + f.project.ID
	other := newKeyedProject(t, f, map[string]any{"team_id": f.project.TeamID, "name": "Mobile"})

	// A rename that does not mention the key leaves it alone.
	rec := call(t, f.mux, http.MethodPut, path, map[string]any{"name": "Kernel"}, f.willC)
	var got keyedProjectWire
	decode(t, rec, &got)
	if rec.Code != http.StatusOK || got.Key == nil || *got.Key != "COR" {
		t.Fatalf("rename: status %d, key %v, want 200 and COR", rec.Code, got.Key)
	}

	rec = call(t, f.mux, http.MethodPut, path, map[string]any{"name": "Kernel", "key": *other.Key}, f.willC)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), CodeProjectKeyTaken) {
		t.Errorf("a taken key: status %d - %.200s, want 409 %s", rec.Code, rec.Body, CodeProjectKeyTaken)
	}

	// Its own key again is not a collision with itself.
	if rec := call(t, f.mux, http.MethodPut, path, map[string]any{"name": "Kernel", "key": "COR"}, f.willC); rec.Code != http.StatusOK {
		t.Errorf("its own key: status %d, want 200", rec.Code)
	}

	rec = call(t, f.mux, http.MethodPut, path, map[string]any{"name": "Kernel", "key": "KRN"}, f.willC)
	decode(t, rec, &got)
	if rec.Code != http.StatusOK || got.Key == nil || *got.Key != "KRN" {
		t.Errorf("a new key: status %d, key %v, want 200 and KRN", rec.Code, got.Key)
	}
}

func TestTicketsAreNumberedWithinTheirProject(t *testing.T) {
	f := newFeed(t)
	other := newKeyedProject(t, f, map[string]any{"team_id": f.project.TeamID, "name": "Mobile"})

	file := func(projectID, title string, header ...string) numberedTicketWire {
		t.Helper()

		rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{"project_id": projectID, "title": title}, f.willC, header...)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("create %s: status %d - %.300s", title, rec.Code, rec.Body)
		}
		var out numberedTicketWire
		decode(t, rec, &out)
		if out.Number == nil || out.Identifier == nil {
			t.Fatalf("%s came back as %+v, want a number and an identifier", title, out)
		}

		return out
	}

	first := file(f.project.ID, "One")
	second := file(f.project.ID, "Two")
	elsewhere := file(other.ID, "Other one")

	if *first.Number != 1 || *first.Identifier != "COR-1" {
		t.Errorf("first is %d %s, want 1 COR-1", *first.Number, *first.Identifier)
	}
	if *second.Number != 2 || *second.Identifier != "COR-2" {
		t.Errorf("second is %d %s, want 2 COR-2", *second.Number, *second.Identifier)
	}
	if *elsewhere.Number != 1 || *elsewhere.Identifier != "MOB-1" {
		t.Errorf("another project's first is %d %s, want 1 MOB-1", *elsewhere.Number, *elsewhere.Identifier)
	}

	// A replayed create takes no number: the counter went back with the transaction.
	keyed := file(f.project.ID, "Three", "Idempotency-Key", "ticket-key-test")
	if again := file(f.project.ID, "Three", "Idempotency-Key", "ticket-key-test"); again.ID != keyed.ID || *again.Number != 3 {
		t.Errorf("replay is %s number %d, want %s number 3", again.ID, *again.Number, keyed.ID)
	}
	// So does a refused one.
	if rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{"project_id": f.project.ID, "title": "No", "status_id": "00000000-0000-4000-8000-000000000000"}, f.willC); rec.Code < 400 {
		t.Fatalf("a ticket with an unknown status was accepted: %d", rec.Code)
	}
	if fourth := file(f.project.ID, "Four"); *fourth.Number != 4 {
		t.Errorf("after a replay and a refusal the next number is %d, want 4", *fourth.Number)
	}

	// Re-keying the project re-names its tickets; the number stays. Read through GET and
	// through the list, which are the two shapes a client sees.
	if rec := call(t, f.mux, http.MethodPut, V1+"/projects/"+f.project.ID, map[string]any{"name": "Core", "key": "KRN"}, f.willC); rec.Code != http.StatusOK {
		t.Fatalf("re-key: status %d - %.200s", rec.Code, rec.Body)
	}
	rec := call(t, f.mux, http.MethodGet, V1+"/tickets/"+second.ID, nil, f.willC)
	var got numberedTicketWire
	decode(t, rec, &got)
	if got.Number == nil || *got.Number != 2 || got.Identifier == nil || *got.Identifier != "KRN-2" {
		t.Errorf("after re-keying, the second ticket is %+v, want 2 KRN-2", got)
	}

	rec = call(t, f.mux, http.MethodPost, V1+"/tickets/list", map[string]any{
		"filter": map[string]any{"op": "and", "conditions": []map[string]any{{"field": "number", "op": "eq", "value": 1}}},
	}, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("list by number: status %d - %.300s", rec.Code, rec.Body)
	}
	var page pageWire[numberedTicketWire]
	decode(t, rec, &page)
	if len(page.Items) != 2 {
		t.Errorf("number eq 1 found %d tickets, want one in each project", len(page.Items))
	}
}
