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

func TestATicketsGitHubStatusOverHTTP(t *testing.T) {
	f := newFeed(t)
	id := f.withStatus(t, "x", f.team(t).Statuses[0].ID).ID
	path := V1 + "/tickets/" + id + "/github"

	type wire struct {
		CI    string `json:"ci"`
		Links []struct {
			Kind  string  `json:"kind"`
			State *string `json:"state"`
			CI    string  `json:"ci"`
			Runs  []struct {
				Workflow   string  `json:"workflow"`
				Conclusion *string `json:"conclusion"`
			} `json:"runs"`
		} `json:"links"`
	}
	read := func() wire {
		t.Helper()
		rec := call(t, f.mux, http.MethodGet, path, nil, f.sarahC)
		if rec.Code != http.StatusOK {
			t.Fatalf("get: %d %.300s", rec.Code, rec.Body)
		}
		var out wire
		decode(t, rec, &out)
		return out
	}

	if got := read(); got.CI != "none" || got.Links == nil || len(got.Links) != 0 {
		t.Errorf("nothing on GitHub: %+v", got)
	}

	for _, q := range []string{
		`INSERT INTO github_link (ticket_id, repo, kind, ref, title, url, state, head_sha, occurred_at)
		 VALUES ('` + id + `', 'o/r', 'pull', '7', 'x', 'https://github.com/o/r/pull/7', 'open', 'aaa', now())`,
		`INSERT INTO github_run (repo, run_id, attempt, workflow, head_sha, status, conclusion, url, created_at, updated_at)
		 VALUES ('o/r', 1, 1, 'CI', 'aaa', 'completed', 'failure', 'https://github.com/o/r/actions/runs/1', now(), now())`,
	} {
		if _, err := f.pool.Exec(testCtx(t), q); err != nil {
			t.Fatal(err)
		}
	}
	got := read()
	if got.CI != "failed" || len(got.Links) != 1 || got.Links[0].Kind != "pull" || *got.Links[0].State != "open" ||
		len(got.Links[0].Runs) != 1 || got.Links[0].Runs[0].Workflow != "CI" || *got.Links[0].Runs[0].Conclusion != "failure" {
		t.Errorf("a failing pull request: %+v", got)
	}

	if rec := call(t, f.mux, http.MethodGet, path, nil, f.carolC); rec.Code != http.StatusNotFound {
		t.Errorf("an outsider: %d", rec.Code)
	}

	// The project's, for a board. A commit newer than the pull request does not hide it.
	if _, err := f.pool.Exec(testCtx(t), `INSERT INTO github_link (ticket_id, repo, kind, ref, title, url, head_sha, occurred_at)
		 VALUES ('`+id+`', 'o/r', 'commit', 'bbb', 'x', 'https://github.com/o/r/commit/bbb', 'bbb', now() + interval '1 minute')`); err != nil {
		t.Fatal(err)
	}
	var projectID string
	if err := f.pool.QueryRow(testCtx(t), `SELECT project_id::text FROM ticket WHERE id = $1::uuid`, id).Scan(&projectID); err != nil {
		t.Fatal(err)
	}
	path = V1 + "/projects/" + projectID + "/github"
	rec := call(t, f.mux, http.MethodGet, path, nil, f.sarahC)
	var board struct {
		Items []struct {
			TicketID string `json:"ticket_id"`
			CI       string `json:"ci"`
			Pull     *struct {
				Ref   string `json:"ref"`
				State string `json:"state"`
			} `json:"pull"`
		} `json:"items"`
	}
	decode(t, rec, &board)
	if len(board.Items) != 1 || board.Items[0].TicketID != id || board.Items[0].CI != "failed" ||
		board.Items[0].Pull == nil || board.Items[0].Pull.Ref != "7" || board.Items[0].Pull.State != "open" {
		t.Errorf("the project's: %d %.300s", rec.Code, rec.Body)
	}
	if rec := call(t, f.mux, http.MethodGet, path, nil, f.carolC); rec.Code != http.StatusNotFound {
		t.Errorf("an outsider on the project's: %d", rec.Code)
	}
}
