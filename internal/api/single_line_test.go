package api

import (
	"net/http"
	"strings"
	"testing"
)

// LBE-75. A title or a name is one visible line. The characters themselves are
// internal/textlimit's test; this one is that every write of a title or name asks.

func TestATitleOrNameIsOneVisibleLine(t *testing.T) {
	f := newFeed(t)
	team, project := f.project.TeamID, f.project.ID

	tk := f.create(t, f.willC, "Fix login")
	doc := f.document(t, f.willC, map[string]any{"title": "Notes", "project_id": project})

	made := func(path string, body map[string]any) string {
		t.Helper()
		rec := call(t, f.mux, http.MethodPost, V1+path, body, f.willC)
		if rec.Code >= 300 {
			t.Fatalf("POST %s: status %d - %.300s", path, rec.Code, rec.Body)
		}
		var got struct {
			ID string `json:"id"`
		}
		decode(t, rec, &got)
		return got.ID
	}
	statuses := "/teams/" + team + "/statuses"
	status := made(statuses, map[string]any{"name": "Review", "color": "blue", "category": "in_progress"})
	label := made("/labels", map[string]any{"team_id": team, "name": "bug", "color": "clay"})
	folder := made("/document-folders", map[string]any{"project_id": project, "name": "Specs"})

	for _, w := range []struct {
		method, path, field string
		body                map[string]any
	}{
		{http.MethodPost, "/tickets", "title", map[string]any{"project_id": project}},
		{http.MethodPut, "/tickets/" + tk.ID, "title", replace("", nil)},
		{http.MethodPost, "/documents", "title", map[string]any{"project_id": project}},
		{http.MethodPut, "/documents/" + doc.ID, "title", map[string]any{"type": "normal", "body": map[string]any{}}},
		{http.MethodPost, "/projects", "name", map[string]any{"team_id": team}},
		{http.MethodPut, "/projects/" + project, "name", map[string]any{}},
		{http.MethodPost, "/teams", "name", map[string]any{"workspace_id": f.will.WorkspaceID}},
		{http.MethodPut, "/teams/" + team, "name", map[string]any{}},
		{http.MethodPost, statuses, "name", map[string]any{"color": "blue", "category": "done"}},
		{http.MethodPut, statuses + "/" + status, "name", map[string]any{}},
		{http.MethodPost, "/labels", "name", map[string]any{"team_id": team, "color": "#010101"}},
		{http.MethodPut, "/labels/" + label, "name", map[string]any{}},
		{http.MethodPost, "/document-folders", "name", map[string]any{"project_id": project}},
		{http.MethodPut, "/document-folders/" + folder, "name", map[string]any{}},
	} {
		for _, text := range []string{"two\nlines", "lab\nnext\u001b[31m", "\u200b\u200b", "\u2060\ufeff", "\u200b\u200d"} {
			w.body[w.field] = text
			rec := call(t, f.mux, w.method, V1+w.path, w.body, f.willC)
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"body.`+w.field+`"`) {
				t.Errorf("%s %s with %s %+q: status %d, want 422 at body.%s - %.300s",
					w.method, w.path, w.field, text, rec.Code, w.field, rec.Body)
			}
		}
	}

	// A description is not a title: it keeps its line breaks. An untitled document stays one.
	body := f.minimal("Second")
	body["description"] = "one\n\n\ttwo"
	if rec := f.post(t, f.willC, body); rec.Code != http.StatusOK {
		t.Errorf("a description of several lines: status %d - %.300s", rec.Code, rec.Body)
	}
	f.document(t, f.willC, map[string]any{"title": "", "project_id": project})
}
