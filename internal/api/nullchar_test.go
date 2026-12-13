package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

// LMRBE-66. A null character in any text is a 422 at its location, never a 500, and a 500
// never carries the inner error's text.

func assertNullRefused(t *testing.T, raw []byte, status int, location string) {
	t.Helper()

	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422: %.400s", status, raw)
	}
	var p problem
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("body %q: %v", raw, err)
	}
	if p.Code != "unprocessable_entity" || len(p.Errors) != 1 || p.Errors[0].Location != location || p.Errors[0].Message != nullMessage {
		t.Errorf("refusal = %+v, want unprocessable_entity at %s", p, location)
	}
	if strings.Contains(string(raw), "SQLSTATE") || strings.Contains(string(raw), "insert") {
		t.Errorf("the refusal names database internals: %s", raw)
	}
}

func TestANullCharacterInRESTTextIsA422AtItsField(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "A ticket", "")

	rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{"project_id": f.project.ID, "title": "bea\x00nul"}, f.willC)
	assertNullRefused(t, rec.Body.Bytes(), rec.Code, "body.title")

	rec = call(t, f.mux, http.MethodPost, V1+"/comments", map[string]any{"ticket_id": tk.ID, "body": "a\x00b"}, f.willC)
	assertNullRefused(t, rec.Body.Bytes(), rec.Code, "body.body")

	// Nested, the document body's own map.
	rec = call(t, f.mux, http.MethodPost, V1+"/documents", map[string]any{"title": "Notes", "project_id": f.project.ID,
		"body": map[string]any{"content": "x\x00y"}}, f.willC)
	assertNullRefused(t, rec.Body.Bytes(), rec.Code, "body.body.content")

	// A literal backslash-u text is not a null character and is kept.
	rec = call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{"project_id": f.project.ID, "title": `not \u0000 a null`}, f.willC)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Errorf("an escaped backslash was refused: %d %.300s", rec.Code, rec.Body)
	}

	// A query parameter.
	rec = call(t, f.mux, http.MethodGet, V1+"/dashboard?x=a%00b", nil, f.willC)
	assertNullRefused(t, rec.Body.Bytes(), rec.Code, "query.x")
}

func TestANullCharacterInMCPTextIsA422AtItsField(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "A ticket", "")
	cs := f.agent(t, "ticket:read", "ticket:write")

	for _, c := range []struct {
		tool     string
		args     map[string]any
		location string
	}{
		{"add_comment", map[string]any{"ticket_id": tk.ID, "body": "before\x00after"}, "body.body"},
		{"create_ticket", map[string]any{"project_id": f.project.ID, "title": "bea\x00nul"}, "body.title"},
		{"save_document", map[string]any{"title": "Notes", "content": "x\x00y", "project_id": f.project.ID}, "body.content"},
	} {
		text, isErr := mcpCall(t, cs, c.tool, c.args)
		if !isErr {
			t.Errorf("%s accepted a null character: %s", c.tool, text)
			continue
		}
		var body struct {
			Status int    `json:"status"`
			Code   string `json:"code"`
			Errors []struct {
				Location string `json:"location"`
				Message  string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &body); err != nil {
			t.Fatalf("%s: %q: %v", c.tool, text, err)
		}
		if body.Status != http.StatusUnprocessableEntity || body.Code != "unprocessable_entity" || len(body.Errors) != 1 ||
			body.Errors[0].Location != c.location || body.Errors[0].Message != nullMessage {
			t.Errorf("%s: %s, want a 422 at %s", c.tool, text, c.location)
		}
	}
}

// A handler's own error is SQL and internals; a 500 says only that something went wrong.
func TestA500NeverCarriesTheInnerErrorText(t *testing.T) {
	inner := errors.New(`ticket: insert: ERROR: invalid byte sequence for encoding "UTF8": 0x00 (SQLSTATE 22021)`)
	m := http.NewServeMux()
	a := NewHumaAPI(m, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	huma.Register(a, huma.Operation{OperationID: "test-fail", Method: http.MethodGet, Path: "/api/v1/test-fail", Summary: "Fails"},
		func(context.Context, *struct{}) (*struct{}, error) { return nil, inner })

	rec := do(t, m, http.MethodGet, "/api/v1/test-fail", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if s := rec.Body.String(); strings.Contains(s, "SQLSTATE") || strings.Contains(s, "insert") || strings.Contains(s, `"errors"`) {
		t.Errorf("the 500 leaks the inner error: %s", s)
	}
	var p problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code != "internal_server_error" {
		t.Errorf("500 body = %s (%v)", rec.Body, err)
	}
}

func TestNullInJSONFindsTheFirstLocation(t *testing.T) {
	for raw, want := range map[string]string{
		`{"a":"x"}`:                     "",
		`{"a":"x\\u0000"}`:              "",
		`{"b":"x\u0000","a":"y\u0000"}`: "body.a",
		`{"a":{"c":["ok","n\u0000"]}}`:  "body.a.c[1]",
		`["\u0000"]`:                    "body[0]",
		`{"k\u0000":1}`:                 "body",
		`{"a":"\u0000"`:                 "", // does not parse: huma's answer, not ours
	} {
		got, _ := nullInJSON([]byte(raw), "body")
		if got != want {
			t.Errorf("nullInJSON(%s) = %q, want %q", raw, got, want)
		}
	}
}
