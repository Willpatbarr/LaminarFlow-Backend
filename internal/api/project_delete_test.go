package api

import (
	"net/http"
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
)

func TestDeletingAProjectTakesItsTicketsAndKeepsItsDocuments(t *testing.T) {
	f := newFeed(t)
	other := createProject(t, f.mux, f.willC, f.project.TeamID, "Other")

	tk := f.ticketWith(t, "Zanzibar ticket", "")
	f.attach(t, f.willC, upload{fields: ownedBy(tk.ID), filename: "a.txt", contentType: "text/plain", data: []byte("hello")})
	m := f.milestone(t, "Soon")
	folder := f.folder(t, f.willC, map[string]any{"project_id": f.project.ID, "name": "Specs"})
	doc := f.document(t, f.willC, map[string]any{"project_id": f.project.ID, "folder_id": folder.ID, "title": "Zanzibar notes", "body": map[string]any{"content": "kept"}})
	f.comment(t, f.willC, map[string]any{"document_id": doc.ID, "body": "Zanzibar remark"})
	elsewhere := f.document(t, f.willC, map[string]any{"project_id": other.ID, "title": "Elsewhere", "body": map[string]any{}})
	if n := len(f.filesOnDisk(t)); n != 1 {
		t.Fatalf("%d files before, want 1", n)
	}

	path := V1 + "/projects/" + f.project.ID
	// Someone of another workspace cannot, and is told there is no such project.
	if rec := call(t, f.mux, http.MethodDelete, path, nil, f.carolC); rec.Code != http.StatusNotFound {
		t.Fatalf("carol's delete: %d, want 404", rec.Code)
	}

	ws := f.open(t, f.cookie(f.sarahC))
	if rec := call(t, f.mux, http.MethodDelete, path, nil, f.willC); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d - %.300s", rec.Code, rec.Body)
	}

	for _, gone := range []string{"/projects/" + f.project.ID, "/tickets/" + tk.ID, "/milestones/" + m.ID, "/document-folders/" + folder.ID} {
		if rec := call(t, f.mux, http.MethodGet, V1+gone, nil, f.willC); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", gone, rec.Code)
		}
	}
	if n := len(f.filesOnDisk(t)); n != 0 {
		t.Errorf("%d files left on disk, want none", n)
	}

	// The document is the team's now, and still found.
	var kept struct {
		TeamID    *string `json:"team_id"`
		ProjectID *string `json:"project_id"`
		FolderID  *string `json:"folder_id"`
		Version   int     `json:"version"`
	}
	decode(t, call(t, f.mux, http.MethodGet, V1+"/documents/"+doc.ID, nil, f.willC), &kept)
	if kept.TeamID == nil || *kept.TeamID != f.project.TeamID || kept.ProjectID != nil || kept.FolderID != nil || kept.Version != doc.Version+1 {
		t.Errorf("kept document = %+v", kept)
	}
	kinds := map[string]int{}
	for _, h := range f.search(t, f.willC, map[string]any{"q": "Zanzibar"}) {
		kinds[h.Type]++
	}
	if kinds["document"] != 1 || kinds["comment"] != 1 || kinds["ticket"] != 0 {
		t.Errorf("search finds %v, want the document and its comment only", kinds)
	}
	decode(t, call(t, f.mux, http.MethodGet, V1+"/documents/"+elsewhere.ID, nil, f.willC), &kept)
	if kept.ProjectID == nil || *kept.ProjectID != other.ID {
		t.Errorf("another project's document moved: %+v", kept)
	}

	if ev := readEvent(t, ws); ev.Type != realtime.DocumentUpdated || ev.DocumentID != doc.ID {
		t.Errorf("first event = %s %s, want the document", ev.Type, ev.DocumentID)
	}
	if ev := readEvent(t, ws); ev.Type != realtime.ProjectDeleted || ev.ProjectID != f.project.ID || ev.TeamID != f.project.TeamID {
		t.Errorf("second event = %+v, want project.deleted", ev)
	}

	if rec := call(t, f.mux, http.MethodDelete, path, nil, f.willC); rec.Code != http.StatusNotFound {
		t.Errorf("deleting it again: %d, want 404", rec.Code)
	}
}

func TestAnAgentRenamesAProjectAndItsTicketIDs(t *testing.T) {
	f := newFeed(t)
	createProject(t, f.mux, f.willC, f.project.TeamID, "Other")
	cs := f.agent(t, "project:read", "project:write")

	var p projectBody
	mcpOK(t, cs, "update_project", map[string]any{"id": f.project.ID, "key": "forg"}, &p)
	if p.Name != "Core" || strOrEmpty(p.Key) != "FORG" {
		t.Errorf("after the letters = %+v", p)
	}
	mcpOK(t, cs, "update_project", map[string]any{"id": f.project.ID, "name": "Forge"}, &p)
	if p.Name != "Forge" || strOrEmpty(p.Key) != "FORG" {
		t.Errorf("after the name = %+v", p)
	}
	if text, isErr := mcpCall(t, cs, "update_project", map[string]any{"id": f.project.ID, "key": "OTH"}); !isErr || errorCode(t, text) != CodeProjectKeyTaken {
		t.Errorf("taken letters: %s", text)
	}
}

// LFS-86: a project's saved views go with it, every owner's, shared or private, where they
// used to be widened to the team and went on showing another project's tickets. A team-wide
// view and another project's views stay. Saved views have no realtime events, so the only
// frame is project.deleted, which tells a client to drop what hung off the project.
func TestDeletingAProjectDeletesItsSavedViews(t *testing.T) {
	f := newFeed(t)
	other := createProject(t, f.mux, f.willC, f.project.TeamID, "Other")

	mine := f.view(t, f.willC, map[string]any{"project_id": f.project.ID, "name": "Core shared", "is_shared": true})
	private := f.view(t, f.sarahC, map[string]any{"project_id": f.project.ID, "name": "Core private"})
	teamWide := f.view(t, f.willC, map[string]any{"name": "Team wide", "is_shared": true})
	elsewhere := f.view(t, f.sarahC, map[string]any{"project_id": other.ID, "name": "Other private"})

	exists := func(id string) bool {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(testCtx(t), `SELECT count(*) FROM saved_view WHERE id = $1::uuid`, id).Scan(&n); err != nil {
			t.Fatalf("count view: %v", err)
		}
		return n == 1
	}

	ws := f.open(t, f.cookie(f.sarahC))
	if rec := call(t, f.mux, http.MethodDelete, V1+"/projects/"+f.project.ID, nil, f.willC); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d - %.300s", rec.Code, rec.Body)
	}

	for name, id := range map[string]string{"will's shared view": mine.ID, "sarah's private view": private.ID} {
		if exists(id) {
			t.Errorf("%s of the deleted project survived", name)
		}
	}
	if rec := call(t, f.mux, http.MethodGet, V1+"/saved-views/"+mine.ID, nil, f.willC); rec.Code != http.StatusNotFound {
		t.Errorf("GET the deleted project's view: %d, want 404", rec.Code)
	}
	for name, id := range map[string]string{"the team-wide view": teamWide.ID, "another project's view": elsewhere.ID} {
		if !exists(id) {
			t.Errorf("%s was deleted with the project", name)
		}
	}
	var kept viewWire
	decode(t, call(t, f.mux, http.MethodGet, V1+"/saved-views/"+elsewhere.ID, nil, f.sarahC), &kept)
	if kept.ProjectID == nil || *kept.ProjectID != other.ID {
		t.Errorf("another project's view changed: %+v", kept)
	}

	if ev := readEvent(t, ws); ev.Type != realtime.ProjectDeleted || ev.ProjectID != f.project.ID {
		t.Errorf("event = %+v, want project.deleted", ev)
	}
	quiet(t, ws)
}
