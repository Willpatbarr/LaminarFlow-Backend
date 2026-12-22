package api

import (
	"net/http"
	"strings"
	"testing"
)

// LBE-75's rule is for new and changed values. Clients send the whole record on an update,
// so a title or name stored before the rule must not block an edit of anything else.

const (
	oldLine  = "old\nline\there"
	otherBad = "other\nline"
)

// storeOldLine writes a value no write accepts any more straight into the row. The statements
// are spelled out so that sqlguard sees them; each table's rule lists this package's tests.
func (f feed) storeOldLine(t *testing.T, table, id string) {
	t.Helper()

	query := map[string]string{
		"ticket":          `UPDATE ticket SET title = $2 WHERE id = $1::uuid`,
		"document":        `UPDATE document SET title = $2 WHERE id = $1::uuid`,
		"project":         `UPDATE project SET name = $2 WHERE id = $1::uuid`,
		"team":            `UPDATE team SET name = $2 WHERE id = $1::uuid`,
		"status":          `UPDATE status SET name = $2 WHERE id = $1::uuid`,
		"label":           `UPDATE label SET name = $2 WHERE id = $1::uuid`,
		"document_folder": `UPDATE document_folder SET name = $2 WHERE id = $1::uuid`,
	}[table]
	tag, err := f.pool.Exec(testCtx(t), query, id, oldLine)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("store the old line in %s: %v, %d rows", table, err, tag.RowsAffected())
	}
}

// storedLine reads the title or name back from the row, whatever an answer said.
func (f feed) storedLine(t *testing.T, table, id string) string {
	t.Helper()

	query := map[string]string{
		"ticket":          `SELECT title FROM ticket WHERE id = $1::uuid`,
		"document":        `SELECT title FROM document WHERE id = $1::uuid`,
		"project":         `SELECT name FROM project WHERE id = $1::uuid`,
		"team":            `SELECT name FROM team WHERE id = $1::uuid`,
		"status":          `SELECT name FROM status WHERE id = $1::uuid`,
		"label":           `SELECT name FROM label WHERE id = $1::uuid`,
		"document_folder": `SELECT name FROM document_folder WHERE id = $1::uuid`,
	}[table]
	var got string
	if err := f.pool.QueryRow(testCtx(t), query, id).Scan(&got); err != nil {
		t.Fatalf("read the line of %s: %v", table, err)
	}

	return got
}

func TestAnUnchangedOldTitleOrNameDoesNotBlockAnUpdate(t *testing.T) {
	f := newFeed(t)
	team, project := f.project.TeamID, f.project.ID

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
	tk := f.create(t, f.willC, "Fix login").ID
	doc := f.document(t, f.willC, map[string]any{"title": "Notes", "project_id": project}).ID
	status := made(statuses, map[string]any{"name": "Review", "color": "blue", "category": "in_progress"})
	label := made("/labels", map[string]any{"team_id": team, "name": "bug", "color": "clay"})
	parent := made("/document-folders", map[string]any{"project_id": project, "name": "Parent"})
	folder := made("/document-folders", map[string]any{"project_id": project, "name": "Specs"})

	for _, c := range []struct {
		table, field, id, path string
		body                   map[string]any // the other fields of the update
		changed                string         // what the answer shows when they were written
	}{
		{"ticket", "title", tk, "/tickets/" + tk, map[string]any{"description": "edited", "status_id": nil, "assignee_id": f.will.AccountID}, `"description":"edited"`},
		{"document", "title", doc, "/documents/" + doc, map[string]any{"type": "normal", "body": map[string]any{"content": "edited"}}, `"content":"edited"`},
		{"project", "name", project, "/projects/" + project, map[string]any{"key": "ZZTOP"}, `"key":"ZZTOP"`},
		{"team", "name", team, "/teams/" + team, map[string]any{}, `"id":"` + team + `"`}, // a team has only a name
		{"status", "name", status, statuses + "/" + status, map[string]any{"color": "teal"}, `"color":"teal"`},
		{"label", "name", label, "/labels/" + label, map[string]any{"color": "violet"}, `"color":"violet"`},
		{"document_folder", "name", folder, "/document-folders/" + folder, map[string]any{"parent_id": parent}, `"parent_id":"` + parent + `"`},
	} {
		t.Run(c.table, func(t *testing.T) {
			f.storeOldLine(t, c.table, c.id)
			stored := func() string { return f.storedLine(t, c.table, c.id) }

			c.body[c.field] = oldLine
			rec := call(t, f.mux, http.MethodPut, V1+c.path, c.body, f.willC)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), c.changed) {
				t.Errorf("unchanged %s: status %d, want 200 with %s - %.400s", c.field, rec.Code, c.changed, rec.Body)
			}
			if got := stored(); got != oldLine {
				t.Errorf("after an unchanged resend the %s is %q, want %q", c.field, got, oldLine)
			}

			// Near misses are changes too: the comparison is exact.
			for _, bad := range []string{otherBad, oldLine + " ", "\u200b"} {
				c.body[c.field] = bad
				rec = call(t, f.mux, http.MethodPut, V1+c.path, c.body, f.willC)
				if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"body.`+c.field+`"`) {
					t.Errorf("%s changed to %+q: status %d, want 422 at body.%s - %.300s", c.field, bad, rec.Code, c.field, rec.Body)
				}
				if got := stored(); got != oldLine {
					t.Errorf("a refused update left the %s %q, want %q", c.field, got, oldLine)
				}
			}

			c.body[c.field] = "One line"
			rec = call(t, f.mux, http.MethodPut, V1+c.path, c.body, f.willC)
			if rec.Code != http.StatusOK || stored() != "One line" {
				t.Errorf("%s changed to a good value: status %d, stored %q - %.300s", c.field, rec.Code, stored(), rec.Body)
			}
		})
	}
}

// The answer to someone outside the workspace must not depend on what the title is.
func TestAnOutsiderCannotProbeAnOldTitle(t *testing.T) {
	f := newFeed(t)
	tk := f.create(t, f.willC, "Fix login")
	f.storeOldLine(t, "ticket", tk.ID)

	for _, title := range []string{oldLine, otherBad} {
		if rec := f.put(t, f.carolC, tk.ID, replace(title, nil)); rec.Code != http.StatusNotFound {
			t.Errorf("title %q from outside: status %d, want 404 - %.300s", title, rec.Code, rec.Body)
		}
	}
}

func TestMCPUpdatesKeepAnOldTitle(t *testing.T) {
	f := newFeed(t)
	tk := f.create(t, f.willC, "Fix login")
	doc := f.document(t, f.willC, map[string]any{"title": "Notes", "project_id": f.project.ID})
	f.storeOldLine(t, "ticket", tk.ID)
	f.storeOldLine(t, "document", doc.ID)
	f.storeOldLine(t, "project", f.project.ID)
	cs := f.agent(t, "ticket:read", "ticket:write", "project:write")

	for _, c := range []struct {
		tool, table, field, id string
		other                  map[string]any
	}{
		{"update_ticket", "ticket", "title", tk.ID, map[string]any{"description": "edited"}},
		{"save_document", "document", "title", doc.ID, map[string]any{"content": "edited"}},
		{"update_project", "project", "name", f.project.ID, map[string]any{"key": "ZZTOP"}},
	} {
		// Left out, the tool fills in the stored value; sent back as read, it is the same.
		c.other["id"] = c.id
		var got map[string]any
		mcpOK(t, cs, c.tool, c.other, &got)
		c.other[c.field] = oldLine
		mcpOK(t, cs, c.tool, c.other, &got)
		if got[c.field] != oldLine {
			t.Errorf("%s answered with %s %q, want the stored %q", c.tool, c.field, got[c.field], oldLine)
		}

		c.other[c.field] = otherBad
		if text, isErr := mcpCall(t, cs, c.tool, c.other); !isErr || !strings.Contains(text, `"body.`+c.field+`"`) {
			t.Errorf("%s to another bad %s: error %v, want a refusal at body.%s - %.300s", c.tool, c.field, isErr, c.field, text)
		}
		if got := f.storedLine(t, c.table, c.id); got != oldLine {
			t.Errorf("a refused %s left the %s %q, want %q", c.tool, c.field, got, oldLine)
		}

		c.other[c.field] = "One line"
		mcpOK(t, cs, c.tool, c.other, &got)
		if got := f.storedLine(t, c.table, c.id); got != "One line" {
			t.Errorf("%s to a good %s stored %q", c.tool, c.field, got)
		}
	}
}
