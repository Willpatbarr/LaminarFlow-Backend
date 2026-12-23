package api

import (
	"net/http"
	"testing"
)

type deletePreviewWire struct {
	Tickets struct {
		Open     int `json:"open"`
		Archived int `json:"archived"`
	} `json:"tickets"`
	Epics            int `json:"epics"`
	Sprints          int `json:"sprints"`
	Milestones       int `json:"milestones"`
	Boards           int `json:"boards"`
	Folders          int `json:"folders"`
	SavedViews       int `json:"saved_views"`
	SavedViewsOthers int `json:"saved_views_others"`
	DocumentsKept    int `json:"documents_kept"`
}

// A project whose tickets are all archived used to look empty to every client, since no
// list reports archived tickets, so the app deleted it after one confirm. The preview
// counts what a delete would take, archived tickets included, and what it would keep.
func TestADeletePreviewCountsWhatADeleteWouldTake(t *testing.T) {
	f := newFeed(t)
	other := createProject(t, f.mux, f.willC, f.project.TeamID, "Other")
	path := V1 + "/projects/" + f.project.ID + "/delete-preview"

	var empty deletePreviewWire
	decode(t, call(t, f.mux, http.MethodGet, path, nil, f.willC), &empty)
	if empty.Tickets.Open != 0 || empty.Tickets.Archived != 0 || empty.Boards != 1 || empty.DocumentsKept != 0 {
		t.Errorf("a new project = %+v, want no tickets and its one board", empty)
	}

	f.ticketWith(t, "Still open", "")
	for _, title := range []string{"Gone one", "Gone two"} {
		tk := f.ticketWith(t, title, "")
		if rec := call(t, f.mux, http.MethodDelete, V1+"/tickets/"+tk.ID, nil, f.willC); rec.Code/100 != 2 {
			t.Fatalf("archive: %d - %.300s", rec.Code, rec.Body)
		}
	}
	f.epic(t, "E")
	f.sprint(t, "S")
	f.milestone(t, "M1")
	f.milestone(t, "M2")
	second := f.newBoard(t, "Second")
	folder := f.folder(t, f.willC, map[string]any{"project_id": f.project.ID, "name": "Specs"})
	f.document(t, f.willC, map[string]any{"project_id": f.project.ID, "folder_id": folder.ID, "title": "Kept", "body": map[string]any{}})
	f.view(t, f.willC, map[string]any{"project_id": f.project.ID, "name": "Mine", "is_shared": true})
	f.view(t, f.sarahC, map[string]any{"project_id": f.project.ID, "name": "Sarah's own"})
	f.view(t, f.willC, map[string]any{"name": "Team wide", "is_shared": true})
	// A team-wide view of one of the projects boards: the boards CASCADE takes it too.
	f.view(t, f.willC, map[string]any{"name": "Second board", "layout": "board", "board_id": second.ID, "is_shared": true})
	f.document(t, f.willC, map[string]any{"project_id": other.ID, "title": "Elsewhere", "body": map[string]any{}})

	rec := call(t, f.mux, http.MethodGet, path, nil, f.sarahC)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d - %.300s", rec.Code, rec.Body)
	}
	var got deletePreviewWire
	decode(t, rec, &got)
	if got.Tickets.Open != 1 || got.Tickets.Archived != 2 {
		t.Errorf("tickets = %+v, want 1 open and 2 archived", got.Tickets)
	}
	if got.Epics != 1 || got.Sprints != 1 || got.Milestones != 2 || got.Boards != 2 || got.Folders != 1 || got.SavedViews != 3 || got.SavedViewsOthers != 2 || got.DocumentsKept != 1 {
		t.Errorf("preview = %+v", got)
	}

	// Others are counted from the caller's side: for will, sarah's private view alone.
	var mine deletePreviewWire
	decode(t, call(t, f.mux, http.MethodGet, path, nil, f.willC), &mine)
	if mine.SavedViews != 3 || mine.SavedViewsOthers != 1 {
		t.Errorf("will's preview = %+v, want 3 views, 1 of them someone else's", mine)
	}

	// Reading it changes nothing.
	if rec := call(t, f.mux, http.MethodGet, V1+"/projects/"+f.project.ID, nil, f.willC); rec.Code != http.StatusOK {
		t.Errorf("project after the preview: %d", rec.Code)
	}

	// Someone of another workspace is told there is no such project, as by GET.
	if rec := call(t, f.mux, http.MethodGet, path, nil, f.carolC); rec.Code != http.StatusNotFound {
		t.Errorf("carol's preview: %d, want 404", rec.Code)
	}
	if rec := call(t, f.mux, http.MethodGet, V1+"/projects/00000000-0000-0000-0000-000000000000/delete-preview", nil, f.willC); rec.Code != http.StatusNotFound {
		t.Errorf("no such project: %d, want 404", rec.Code)
	}
}
