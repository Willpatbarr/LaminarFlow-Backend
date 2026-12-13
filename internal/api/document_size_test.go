package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"
)

// LBE-65. One size limit for a document, whichever way it is saved: the service refuses a
// body over document.MaxBodyBytes with document_too_large, and the REST routes accept any
// request that carries a body the service took, so a document an agent saved can always be
// saved again from the app.

func TestADocumentAnAgentSavedCanBeSavedAgainOverREST(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")

	// 900 KB of text, under the service's limit, holding slashes: a client that writes "/"
	// as "\/" (Swift's JSONEncoder does) sends 1.35 MB, past the 1 MiB huma would allow.
	content := strings.Repeat("a/", 450_000)

	var doc documentBody
	mcpOK(t, cs, "save_document", map[string]any{"title": "big", "content": content, "project_id": f.project.ID}, &doc)

	escaped := strings.ReplaceAll(content+" edited", "/", `\/`)
	raw := json.RawMessage(`{"title":"big","type":"normal","body":{"content":"` + escaped + `"}}`)
	if len(raw) <= 1<<20 {
		t.Fatalf("the request is only %d bytes; the test needs one over 1 MiB", len(raw))
	}

	rec := call(t, f.mux, http.MethodPut, V1+"/documents/"+doc.ID, raw, f.willC, "If-Match", `"1"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("saving the agent's document back over REST: %d %.300s", rec.Code, rec.Body)
	}
	var got documentWire
	decode(t, rec, &got)
	if got.Body["content"] != content+" edited" {
		t.Errorf("the saved content is %d characters, want the edit", len(got.Body["content"].(string)))
	}
}

func TestADocumentOverTheLimitIsRefusedTheSameWayEverywhere(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")

	big := strings.Repeat("x", document.MaxBodyBytes+1)

	text, isErr := mcpCall(t, cs, "save_document", map[string]any{"title": "big", "content": big, "project_id": f.project.ID})
	if !isErr || errorCode(t, text) != CodeDocumentTooLarge {
		t.Errorf("save_document over the limit: %.300s (isError %v), want document_too_large", text, isErr)
	}

	rec := call(t, f.mux, http.MethodPost, V1+"/documents",
		map[string]any{"title": "big", "body": map[string]string{"content": big}}, f.willC)
	wantDocProblem(t, rec, http.StatusRequestEntityTooLarge, CodeDocumentTooLarge, "")

	d := f.document(t, f.willC, map[string]any{"title": "small", "body": map[string]string{"content": "x"}})
	rec = call(t, f.mux, http.MethodPut, V1+"/documents/"+d.ID,
		map[string]any{"title": "small", "body": map[string]string{"content": big}}, f.willC)
	wantDocProblem(t, rec, http.StatusRequestEntityTooLarge, CodeDocumentTooLarge, "")
}

func TestAnOversizeMCPRequestIsRefusedInTheErrorEnvelope(t *testing.T) {
	f := newFeed(t)

	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_document","arguments":{"content":"` +
		strings.Repeat("x", mcpMaxRequestBytes) + `"}}}`
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+MCPPath, bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range f.tokenHeader(t, "ticket:read", "ticket:write") {
		req.Header[k] = v
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	var e Error
	if resp.StatusCode != http.StatusRequestEntityTooLarge || json.Unmarshal(body, &e) != nil || e.Code != "request_entity_too_large" {
		t.Errorf("status %d body %.200s, want 413 request_entity_too_large in the error envelope", resp.StatusCode, body)
	}
}
