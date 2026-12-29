package api

import (
	"net/http"
	"testing"
)

type githubRulesWire struct {
	Mode    string `json:"mode"`
	Version int    `json:"version"`
	Rules   []struct {
		Trigger       string   `json:"trigger"`
		From          string   `json:"from"`
		FromStatusIDs []string `json:"from_status_ids"`
		ClosingOnly   bool     `json:"closing_only"`
		Repo          string   `json:"repo"`
		ToStatusID    *string  `json:"to_status_id"`
		Enabled       bool     `json:"enabled"`
		Problem       *string  `json:"problem"`
	} `json:"rules"`
	Triggers []struct {
		Name string `json:"name"`
	} `json:"triggers"`
}

func TestGitHubRulesOverHTTP(t *testing.T) {
	f := newFeed(t)
	path := V1 + "/teams/" + f.project.TeamID + "/github-rules"
	read := func() githubRulesWire {
		t.Helper()
		rec := call(t, f.mux, http.MethodGet, path, nil, f.sarahC)
		if rec.Code != http.StatusOK {
			t.Fatalf("get: %d %.300s", rec.Code, rec.Body)
		}
		var out githubRulesWire
		decode(t, rec, &out)
		return out
	}

	start := read()
	if start.Mode != "test" || start.Version != 0 || len(start.Rules) == 0 || len(start.Triggers) == 0 {
		t.Fatalf("never saved: %+v", start)
	}

	to := f.team(t).Statuses[0].ID
	rule := func(trigger string) map[string]any {
		return map[string]any{"trigger": trigger, "from": "any", "from_status_ids": []string{}, "closing_only": true,
			"repo": "o/r", "to_status_id": to, "enabled": true}
	}
	body := map[string]any{"mode": "live", "version": 0, "rules": []any{rule("landed")}}
	if rec := call(t, f.mux, http.MethodPut, path, body, f.willC); rec.Code != http.StatusOK {
		t.Fatalf("put: %d %.300s", rec.Code, rec.Body)
	}
	got := read()
	if got.Mode != "live" || got.Version != 1 || len(got.Rules) != 1 || *got.Rules[0].ToStatusID != to ||
		!got.Rules[0].ClosingOnly || got.Rules[0].Repo != "o/r" || got.Rules[0].Problem != nil {
		t.Errorf("saved: %+v", got)
	}

	assertError := func(rec int, raw []byte, status int, what string) {
		t.Helper()
		if rec != status {
			t.Errorf("%s: %d %.300s, want %d", what, rec, raw, status)
		}
	}
	rec := call(t, f.mux, http.MethodPut, path, body, f.willC)
	assertError(rec.Code, rec.Body.Bytes(), http.StatusConflict, "a stale save")

	body["version"], body["rules"] = 1, []any{rule("landed"), rule("sneezed")}
	rec = call(t, f.mux, http.MethodPut, path, body, f.willC)
	assertError(rec.Code, rec.Body.Bytes(), http.StatusUnprocessableEntity, "an unknown trigger")
	var e struct {
		Code   string `json:"code"`
		Errors []struct {
			Location string `json:"location"`
		} `json:"errors"`
	}
	decode(t, rec, &e)
	if e.Code != CodeGitHubRuleInvalid || len(e.Errors) != 1 || e.Errors[0].Location != "body.rules[1].trigger" {
		t.Errorf("error = %+v", e)
	}

	log := V1 + "/teams/" + f.project.TeamID + "/github-log"
	if rec := call(t, f.mux, http.MethodGet, log, nil, f.willC); rec.Code != http.StatusOK || rec.Body.String() == "" {
		t.Errorf("log: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{path, log} {
		if rec := call(t, f.mux, http.MethodGet, p, nil, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with no caller: %d", p, rec.Code)
		}
		if rec := call(t, f.mux, http.MethodGet, p, nil, f.carolC); rec.Code != http.StatusNotFound {
			t.Errorf("%s for an outsider: %d", p, rec.Code)
		}
	}
}

// What a rule is read back with is everything it was saved with, and problem.
func TestAReadRuleHasEveryFieldOfASavedOne(t *testing.T) {
	schemas := NewHumaAPI(http.NewServeMux(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).
		OpenAPI().Components.Schemas.Map()
	in, out := schemas["GithubRuleBody"], schemas["GithubRuleOut"]
	if in == nil || out == nil || len(in.Properties) == 0 {
		t.Fatalf("schemas missing: %v, %v", in, out)
	}
	for name := range in.Properties {
		if out.Properties[name] == nil {
			t.Errorf("GithubRuleOut has no %s", name)
		}
	}
	if len(out.Properties) != len(in.Properties)+1 {
		t.Errorf("GithubRuleOut has %d members, want %d", len(out.Properties), len(in.Properties)+1)
	}
}
