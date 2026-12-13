package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// LFW-109. A write made with an API token says which token, on the activity entry and on
// the comment, over REST, over the change feed and through MCP; a session write says null;
// and the token's label outlives its revocation.

type viaTokenWire struct {
	ID    *string `json:"id"`
	Label string  `json:"label"`
}

// viaOf reads via_token out of a decoded object, failing when the key is missing: the field
// is always sent, null for a session write.
func viaOf(t *testing.T, what string, obj map[string]any) *viaTokenWire {
	t.Helper()

	v, ok := obj["via_token"]
	if !ok {
		t.Fatalf("%s has no via_token key: %v", what, obj)
	}
	if v == nil {
		return nil
	}
	raw, _ := json.Marshal(v)
	var out viaTokenWire
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s via_token %s: %v", what, raw, err)
	}
	if len(v.(map[string]any)) != 2 {
		t.Errorf("%s via_token = %s, want only id and label", what, raw)
	}

	return &out
}

func (f feed) rawHistory(t *testing.T, cookie, kind, id string) []map[string]any {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/activity/list", map[string]any{"filter": entity(kind, id)}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("list activity: %d %.300s", rec.Code, rec.Body)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	decode(t, rec, &out)

	return out.Items
}

func (f feed) rawComments(t *testing.T, cookie, ticketID string) []map[string]any {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/comments/list", map[string]any{
		"filter": map[string]any{"op": "and", "conditions": []map[string]any{{"field": "ticket_id", "op": "eq", "value": ticketID}}},
	}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("list comments: %d %.300s", rec.Code, rec.Body)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	decode(t, rec, &out)

	return out.Items
}

func wantVia(t *testing.T, what string, got *viaTokenWire, tok createdToken) {
	t.Helper()

	if got == nil || got.ID == nil || *got.ID != tok.ID || got.Label != tok.Label {
		t.Errorf("%s via_token = %+v, want {id: %s, label: %q}", what, got, tok.ID, tok.Label)
	}
}

func TestATokenWriteNamesTheTokenAndASessionWriteSaysNull(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Fix login", "")
	tok := createToken(t, f.mux, f.willC, "ticket:read", "ticket:write")
	watcher := f.open(t, f.cookie(f.sarahC))

	// By hand, in the browser: created above, and a session comment.
	if rec := f.postComment(t, f.willC, map[string]any{"ticket_id": tk.ID, "body": "by hand"}); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("session comment: %d %s", rec.Code, rec.Body)
	}
	if ev := readEvent(t, watcher); ev.Type != "comment.created" || viaOf(t, "session comment.created", ev.Comment) != nil {
		t.Errorf("session comment event = %+v, want via_token null", ev)
	}

	// The same account, with its token.
	rec := call(t, f.mux, http.MethodPut, V1+"/tickets/"+tk.ID,
		replace("Agent title", map[string]any{"description": ""}), "", bearer(tok.Token)...)
	if rec.Code != http.StatusOK {
		t.Fatalf("token update: %d %s", rec.Code, rec.Body)
	}
	if ev := readEvent(t, watcher); ev.Type != "ticket.updated" {
		t.Fatalf("after the token update the feed said %+v", ev)
	}
	ev := readEventAny(t, watcher)
	if ev.Type != "activity.created" {
		t.Fatalf("want activity.created after ticket.updated, got %+v", ev)
	}
	wantVia(t, "activity.created", viaOf(t, "activity.created", ev.Activity), tok)

	rec = f.postComment(t, "", map[string]any{"ticket_id": tk.ID, "body": "by the agent"}, bearer(tok.Token)...)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("token comment: %d %s", rec.Code, rec.Body)
	}
	var created map[string]any
	decode(t, rec, &created)
	wantVia(t, "POST /comments response", viaOf(t, "POST /comments", created), tok)
	if ev := readEvent(t, watcher); ev.Type != "comment.created" {
		t.Fatalf("after the token comment the feed said %+v", ev)
	} else {
		wantVia(t, "comment.created", viaOf(t, "comment.created", ev.Comment), tok)
	}

	// The lists a browser reads, newest first.
	items := f.rawHistory(t, f.sarahC, "ticket", tk.ID)
	if len(items) != 2 {
		t.Fatalf("history = %v, want created and the title change", items)
	}
	wantVia(t, "title entry", viaOf(t, "title entry", items[0]), tok)
	if viaOf(t, "created entry", items[1]) != nil {
		t.Errorf("the session create carries a token: %v", items[1])
	}

	comments := f.rawComments(t, f.sarahC, tk.ID)
	if len(comments) != 2 {
		t.Fatalf("comments = %v", comments)
	}
	if viaOf(t, "session comment", comments[0]) != nil {
		t.Errorf("the session comment carries a token: %v", comments[0])
	}
	wantVia(t, "token comment", viaOf(t, "token comment", comments[1]), tok)

	// Revoked, the token no longer works, and what it did still names it.
	if rec := call(t, f.mux, http.MethodDelete, V1+"/auth/tokens/"+tok.ID, nil, f.willC); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	wantVia(t, "title entry after revoke", viaOf(t, "title entry", f.rawHistory(t, f.willC, "ticket", tk.ID)[0]), tok)
	wantVia(t, "token comment after revoke", viaOf(t, "token comment", f.rawComments(t, f.willC, tk.ID)[1]), tok)
}

func TestMCPWritesNameTheirToken(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Fix login", "")
	cs := f.agent(t, "ticket:read", "ticket:write")

	var added map[string]any
	mcpOK(t, cs, "add_comment", map[string]any{"ticket_id": tk.ID, "body": "Picking this up."}, &added)
	via := viaOf(t, "add_comment", added)
	if via == nil || via.ID == nil || via.Label != "scoped" {
		t.Fatalf("add_comment via_token = %+v, want the agent's token labelled scoped", via)
	}

	var edited ticketBody
	mcpOK(t, cs, "update_ticket", map[string]any{"id": tk.ID, "title": "Agent title"}, &edited)

	items := f.rawHistory(t, f.willC, "ticket", tk.ID)
	if got := viaOf(t, "title entry", items[0]); got == nil || got.ID == nil || *got.ID != *via.ID || got.Label != "scoped" {
		t.Errorf("update_ticket entry via_token = %+v, want %+v", got, via)
	}

	var thread struct {
		Items []map[string]any `json:"items"`
	}
	mcpOK(t, cs, "list_comments", map[string]any{"ticket_id": tk.ID}, &thread)
	if len(thread.Items) != 1 {
		t.Fatalf("list_comments = %v", thread.Items)
	}
	if got := viaOf(t, "list_comments", thread.Items[0]); got == nil || got.Label != "scoped" {
		t.Errorf("list_comments via_token = %+v", got)
	}
}
