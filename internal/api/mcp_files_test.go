package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The folder, upload and review request tools, walked the way an agent uses them: make a
// folder inside a folder, file a document there, upload an image to it and show it in the
// text, then ask a teammate to review a link in it.
func TestMCPFoldersUploadsAndReviews(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")
	watcher := f.open(t, f.cookie(f.sarahC))

	var planning, timeline folderBody
	mcpOK(t, cs, "create_document_folder", map[string]any{"project_id": f.project.ID, "name": "Planning"}, &planning)
	if planning.ParentID != nil || planning.Name != "Planning" || planning.ProjectID != f.project.ID {
		t.Fatalf("create_document_folder = %+v", planning)
	}
	if ev := readEvent(t, watcher); ev.Type != "document_folder.created" {
		t.Errorf("after create_document_folder the feed said %+v", ev)
	}
	mcpOK(t, cs, "create_document_folder", map[string]any{"project_id": f.project.ID, "parent_id": planning.ID, "name": "Timeline"}, &timeline)
	if timeline.ParentID == nil || *timeline.ParentID != planning.ID {
		t.Fatalf("Timeline's parent is %v, want %s", timeline.ParentID, planning.ID)
	}
	readEvent(t, watcher)

	link := "https://example.com/roadmap"
	var doc documentBody
	mcpOK(t, cs, "save_document", map[string]any{"title": "Roadmap", "project_id": f.project.ID, "folder_id": timeline.ID,
		"content": "Plan · see " + link + " for more."}, &doc)
	if doc.FolderID == nil || *doc.FolderID != timeline.ID {
		t.Fatalf("save_document create with folder_id filed it in %v, want %s", doc.FolderID, timeline.ID)
	}
	readEvent(t, watcher)

	// An edit moves it to the top level and back.
	mcpOK(t, cs, "save_document", map[string]any{"id": doc.ID, "folder_id": "none"}, &doc)
	if doc.FolderID != nil {
		t.Errorf("folder_id none left it in %v", *doc.FolderID)
	}
	mcpOK(t, cs, "save_document", map[string]any{"id": doc.ID, "folder_id": timeline.ID}, &doc)
	if doc.FolderID == nil || *doc.FolderID != timeline.ID {
		t.Errorf("folder_id on an edit filed it in %v, want %s", doc.FolderID, timeline.ID)
	}
	if !strings.Contains(doc.Body["content"].(string), link) {
		t.Errorf("moving the document changed its text: %v", doc.Body)
	}
	readEvent(t, watcher)
	readEvent(t, watcher)

	var prep uploadPrepared
	mcpOK(t, cs, "prepare_attachment_upload", map[string]any{"document_id": doc.ID, "filename": "timeline.png"}, &prep)
	if !strings.HasPrefix(prep.UploadURL, f.srv.URL+V1+"/attachment-uploads/") || prep.Method != http.MethodPut ||
		prep.MaxBytes != testMaxAttachmentBytes || time.Until(prep.ExpiresAt) < 9*time.Minute {
		t.Fatalf("prepare_attachment_upload = %+v", prep)
	}

	put := func(url string, body []byte) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "image/png")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// No Authorization header: the address is the credential.
	resp, raw := put(prep.UploadURL, tinyPNG)
	var up uploadedBody
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &up) != nil {
		t.Fatalf("upload: %d %s", resp.StatusCode, raw)
	}
	if up.DocumentID == nil || *up.DocumentID != doc.ID || up.ContentType != "image/png" || up.CreatedBy == nil ||
		*up.CreatedBy != f.will.AccountID || up.Markdown != "![timeline.png]("+V1+"/attachments/"+up.ID+")" {
		t.Errorf("uploaded = %+v", up)
	}
	// LFW-102. The upload is announced like a REST one.
	if ev := readEvent(t, watcher); ev.Type != "attachment.created" || ev.AttachmentID != up.ID || ev.DocumentID != doc.ID {
		t.Errorf("after the upload the feed said %+v", ev)
	}

	// Once only.
	if resp, raw = put(prep.UploadURL, tinyPNG); resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), CodeUploadNotFound) {
		t.Errorf("a second PUT to the same address: %d %s, want 404 %s", resp.StatusCode, raw, CodeUploadNotFound)
	}
	if resp, _ = put(f.srv.URL+V1+"/attachment-uploads/made-up", tinyPNG); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a made-up address: %d, want 404", resp.StatusCode)
	}

	// The image goes in the text, and the person sees it in the document's attachments.
	mcpOK(t, cs, "save_document", map[string]any{"id": doc.ID, "content": up.Markdown + "\n\nPlan · see " + link + " for more."}, &doc)
	readEvent(t, watcher)
	rec := call(t, f.mux, http.MethodPost, V1+"/attachments/list", map[string]any{"filter": byDocument(doc.ID)}, f.sarahC)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), up.ID) {
		t.Errorf("sarah's list of the document's attachments: %d %.300s", rec.Code, rec.Body)
	}

	// Review the link, found by its text. The offsets count characters, and · is one.
	var rr reviewRequestBody
	mcpOK(t, cs, "create_review_request", map[string]any{"document_id": doc.ID, "anchor_text": link,
		"body": "Can you check this link?", "reviewer_ids": []string{f.sarah.AccountID}}, &rr)
	content := doc.Body["content"].(string)
	wantStart := len([]rune(content[:strings.Index(content, link)]))
	if rr.RegionStart != wantStart || rr.RegionEnd != wantStart+len(link) || rr.AnchorText == nil || *rr.AnchorText != link ||
		rr.ReviewStatus != "pending" || len(rr.Reviewers) != 1 || rr.Reviewers[0].AccountID != f.sarah.AccountID {
		t.Errorf("create_review_request = %+v, want %d..%d", rr, wantStart, wantStart+len(link))
	}
	if ev := readEvent(t, watcher); ev.Type != "review_request.created" || ev.DocumentID != doc.ID {
		t.Errorf("after create_review_request the feed said %+v", ev)
	}

	for name, c := range map[string]struct {
		args map[string]any
		code string
	}{
		"text that is not there": {map[string]any{"document_id": doc.ID, "anchor_text": "nowhere", "body": "x",
			"reviewer_ids": []string{f.sarah.AccountID}}, CodeAnchorNotFound},
		"text that is there twice": {map[string]any{"document_id": doc.ID, "anchor_text": "e", "body": "x",
			"reviewer_ids": []string{f.sarah.AccountID}}, CodeAnchorAmbiguous},
		"both owners": {map[string]any{"document_id": doc.ID, "ticket_id": doc.ID, "filename": "x.png"}, ""},
	} {
		tool := "create_review_request"
		if strings.Contains(name, "owners") {
			tool = "prepare_attachment_upload"
		}
		text, isErr := mcpCall(t, cs, tool, c.args)
		if !isErr || (c.code != "" && errorCode(t, text) != c.code) {
			t.Errorf("%s: isError %v, %s - want code %q", name, isErr, text, c.code)
		}
	}
}

func TestFindAnchorCountsCharacters(t *testing.T) {
	for _, c := range []struct {
		text, needle string
		occ          int
		start, end   int
		code         string
	}{
		{"abc", "b", 0, 1, 2, ""},
		{"é · link", "link", 0, 4, 8, ""},
		{"x y x", "x", 2, 4, 5, ""},
		{"x y x", "x", 0, 0, 0, CodeAnchorAmbiguous},
		{"x y x", "x", 3, 0, 0, CodeAnchorNotFound},
		{"abc", "z", 0, 0, 0, CodeAnchorNotFound},
	} {
		start, end, err := findAnchor(c.text, c.needle, c.occ)
		if c.code != "" {
			var e *Error
			if err == nil || !errors.As(err, &e) || e.Code != c.code {
				t.Errorf("findAnchor(%q, %q, %d) err %v, want %s", c.text, c.needle, c.occ, err, c.code)
			}
			continue
		}
		if err != nil || start != c.start || end != c.end {
			t.Errorf("findAnchor(%q, %q, %d) = %d, %d, %v; want %d, %d", c.text, c.needle, c.occ, start, end, err, c.start, c.end)
		}
	}
}

func TestUploadGrantsExpireAndWorkOnce(t *testing.T) {
	u := newUploadGrants()
	now := time.Now()
	u.now = func() time.Time { return now }

	tok, err := u.issue(uploadGrant{accountID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := u.take(tok); !ok {
		t.Fatal("a fresh grant was refused")
	}
	if _, ok := u.take(tok); ok {
		t.Error("a grant worked twice")
	}

	tok, _ = u.issue(uploadGrant{accountID: "a"})
	now = now.Add(uploadGrantTTL)
	if _, ok := u.take(tok); ok {
		t.Error("an expired grant worked")
	}
}
