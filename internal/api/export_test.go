package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/export"
)

// LAM-102. POST /export over the wire: session only, a zip of JSON files and Markdown
// documents, and no credential in it.

func zipFiles(t *testing.T, b []byte) map[string][]byte {
	t.Helper()

	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name], _ = io.ReadAll(rc)
		rc.Close()
	}

	return out
}

func TestExportIsASessionOnlyZipOfJSONAndMarkdown(t *testing.T) {
	f := newFeed(t)

	tk := f.ticketWith(t, "Ship the export", "")
	normal := f.document(t, f.willC, map[string]any{"title": "Meeting notes", "project_id": f.project.ID, "body": map[string]any{"content": "# Agenda\n\n- one"}})
	typeID, fields := f.aspectType(t, f.willC, "Goal", "Risks")
	aspect := f.document(t, f.willC, map[string]any{"title": "Plan", "project_id": f.project.ID, "type": "aspect", "aspect_type_id": typeID,
		"body": map[string]any{fields[0]: "Make it **work**", fields[1]: "None"}})
	f.attach(t, f.willC, upload{fields: ownedBy(tk.ID), filename: "shot.png", contentType: "image/png", data: tinyPNG})

	// 401 with no credential, 403 for any token, even one holding every scope.
	assertCode(t, call(t, f.mux, http.MethodPost, V1+"/export", nil, ""), http.StatusUnauthorized, "unauthorized")
	tok := createToken(t, f.mux, f.willC, "ticket:read", "ticket:write", "aspect:read")
	assertCode(t, call(t, f.mux, http.MethodPost, V1+"/export", nil, "", bearer(tok.Token)...), http.StatusForbidden, "insufficient_scope")

	rec := call(t, f.mux, http.MethodPost, V1+"/export", nil, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %.300s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="laminarflow-export-`) {
		t.Errorf("Content-Disposition = %q", cd)
	}

	files := zipFiles(t, rec.Body.Bytes())

	var m export.Manifest
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.SchemaVersion < 44 || m.Documents != 2 || m.Files["tickets.json"] != 1 || m.Files["attachments.json"] != 1 {
		t.Errorf("manifest = %+v", m)
	}
	for _, name := range []string{"tickets.json", "documents.json", "teams.json", "projects.json", "settings.json", "aspect_types.json", "aspect_type_fields.json", "attachments.json", "accounts.json"} {
		if files[name] == nil {
			t.Errorf("missing %s; have %v", name, keys(files))
		}
	}

	if !strings.Contains(string(files["tickets.json"]), "Ship the export") {
		t.Errorf("tickets.json does not hold the ticket")
	}
	// Metadata only: the body is the Markdown file's job.
	if strings.Contains(string(files["documents.json"]), "Agenda") || !strings.Contains(string(files["documents.json"]), normal.ID) {
		t.Errorf("documents.json = %.400s", files["documents.json"])
	}

	if got := string(files["documents/"+normal.ID+".md"]); got != "# Meeting notes\n\n# Agenda\n\n- one\n" {
		t.Errorf("normal document = %q", got)
	}
	if got := string(files["documents/"+aspect.ID+".md"]); got != "# Plan\n\n## Goal\n\nMake it **work**\n\n## Risks\n\nNone\n" {
		t.Errorf("aspect document = %q", got)
	}

	// Credentials never leave.
	for _, name := range []string{"api_tokens.json", "sessions.json", "search_indexes.json"} {
		if files[name] != nil {
			t.Errorf("%s was exported", name)
		}
	}
	all := ""
	for _, b := range files {
		all += string(b)
	}
	if strings.Contains(all, "password_hash") || strings.Contains(all, "token_hash") || strings.Contains(all, tok.Token) {
		t.Errorf("a credential is in the export")
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}

	return out
}

// LMRBE-57. The export holds only what the caller can read over the API: their own
// workspace's rows, shared saved views and their own private ones, and their own
// dashboard. Carol is in a second workspace (newFeed); Sarah shares Will's.
func TestExportHoldsOnlyWhatTheCallerCanRead(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Will's ticket", "")
	mine := f.view(t, f.willC, map[string]any{"name": "will private view", "is_shared": false})
	theirs := f.view(t, f.sarahC, map[string]any{"name": "sarah private view", "is_shared": false})
	shared := f.view(t, f.sarahC, map[string]any{"name": "sarah shared view", "is_shared": true})
	f.changed(t, f.willC, map[string]any{"do": "add_project", "project_id": f.project.ID, "hue": "blue", "symbol": "leaf.fill"})
	f.changed(t, f.sarahC, map[string]any{"do": "add_project", "project_id": f.project.ID, "hue": "green", "symbol": "leaf.fill"})

	team := createTeam(t, f.mux, f.carolC, f.carol.WorkspaceID, "Carol's team")
	project := createProject(t, f.mux, f.carolC, team.ID, "Carol's project")
	rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{"project_id": project.ID, "title": "Carol's ticket"}, f.carolC)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("carol's ticket: %d %s", rec.Code, rec.Body)
	}
	carolDoc := f.document(t, f.carolC, map[string]any{"title": "Carol's notes", "project_id": project.ID, "body": map[string]any{"content": "carol body"}})
	f.changed(t, f.carolC, map[string]any{"do": "add_project", "project_id": project.ID, "hue": "blue", "symbol": "leaf.fill"})

	exportAs := func(cookie string) (map[string][]byte, string) {
		t.Helper()
		rec := call(t, f.mux, http.MethodPost, V1+"/export", nil, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("export: %d %.300s", rec.Code, rec.Body)
		}
		files := zipFiles(t, rec.Body.Bytes())
		all := ""
		for _, b := range files {
			all += string(b)
		}
		return files, all
	}

	files, all := exportAs(f.willC)
	for _, want := range []string{"Will's ticket", mine.ID, shared.ID, "sarah@example.com", f.will.AccountID} {
		if !strings.Contains(all, want) {
			t.Errorf("will's export is missing %q", want)
		}
	}
	for _, leak := range []string{theirs.ID, "sarah private view", "Carol's team", "Carol's project", "Carol's ticket", "Carol's notes", "carol body", "carol@example.com", f.carol.WorkspaceID, carolDoc.ID} {
		if strings.Contains(all, leak) {
			t.Errorf("will's export holds %q", leak)
		}
	}
	if files["documents/"+carolDoc.ID+".md"] != nil {
		t.Errorf("will's export holds carol's document file")
	}
	var dashboards []struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(files["dashboards.json"], &dashboards); err != nil {
		t.Fatalf("dashboards.json: %v", err)
	}
	if len(dashboards) == 0 {
		t.Errorf("will's own dashboard is not in his export")
	}
	for _, d := range dashboards {
		if d.AccountID != f.will.AccountID {
			t.Errorf("will's export holds the dashboard of %s", d.AccountID)
		}
	}

	_, all = exportAs(f.carolC)
	for _, want := range []string{"Carol's ticket", "carol body", "Carol's team"} {
		if !strings.Contains(all, want) {
			t.Errorf("carol's export is missing %q", want)
		}
	}
	for _, leak := range []string{"Will's ticket", "Platform", shared.ID, mine.ID, "will@example.com", f.will.WorkspaceID} {
		if strings.Contains(all, leak) {
			t.Errorf("carol's export holds %q", leak)
		}
	}
}

// LBE-59. The idempotency table's file was idempotency_keies.json. Every file name is
// listed, in the zip and in the manifest, because scripts read the export by name.
func TestExportFileNamesArePluralTableNames(t *testing.T) {
	f := newFeed(t)

	rec := call(t, f.mux, http.MethodPost, V1+"/export", nil, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %.300s", rec.Code, rec.Body)
	}
	files := zipFiles(t, rec.Body.Bytes())

	var m export.Manifest
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}

	want := []string{
		"accounts.json", "activities.json", "aspect_type_fields.json", "aspect_types.json", "attachments.json",
		"board_column_statuses.json", "board_columns.json", "boards.json", "comment_reviewers.json", "comments.json",
		"dashboards.json", "document_folders.json", "documents.json", "epics.json", "github_automations.json", "github_events.json", "github_links.json", "github_rule_froms.json", "github_rules.json", "idempotency_keys.json",
		"labels.json", "milestones.json", "projects.json", "saved_views.json", "search_index_versions.json",
		"settings.json", "sprints.json", "statuses.json", "team_boards.json", "team_column_statuses.json", "team_columns.json", "team_members.json", "teams.json", "ticket_counters.json",
		"ticket_documents.json", "ticket_labels.json", "ticket_sprints.json", "tickets.json",
		"workspace_members.json", "workspaces.json",
	}

	var inZip, inManifest []string
	for name := range files {
		if name != "manifest.json" && !strings.HasPrefix(name, "documents/") {
			inZip = append(inZip, name)
		}
	}
	for name := range m.Files {
		inManifest = append(inManifest, name)
	}
	slices.Sort(want)
	slices.Sort(inZip)
	slices.Sort(inManifest)

	if !slices.Equal(inZip, want) {
		t.Errorf("zip holds %v\nwant %v", inZip, want)
	}
	if !slices.Equal(inManifest, want) {
		t.Errorf("manifest lists %v\nwant %v", inManifest, want)
	}
}
