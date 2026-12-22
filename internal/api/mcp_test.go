package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LAM-197. The MCP endpoint, driven the way Claude Code drives it: the SDK's own client over
// a real HTTP server, a mcpBearer token in the Authorization header, against a real database.
// Every write below is checked where a person would see it - the activity list over REST and
// the change feed over the WebSocket - because the point of the endpoint is that an agent's
// change is indistinguishable from anyone else's.

// mcpBearer puts the token on every request the client makes, as `--header "Authorization: ..."`
// does for `claude mcp add`.
type mcpBearer struct{ header http.Header }

func (b mcpBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range b.header {
		r.Header[k] = v
	}

	return http.DefaultTransport.RoundTrip(r)
}

// agent connects an MCP client session holding a token with these scopes.
func (f feed) agent(t *testing.T, scopes ...auth.Scope) *mcp.ClientSession {
	t.Helper()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(testCtx(t),
		&mcp.StreamableClientTransport{
			Endpoint:   f.srv.URL + MCPPath,
			HTTPClient: &http.Client{Transport: mcpBearer{f.tokenHeader(t, scopes...)}},
		}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	return cs
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()

	res, err := cs.ListTools(testCtx(t), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}

	names := make([]string, len(res.Tools))
	for i, tool := range res.Tools {
		names[i] = tool.Name
	}
	sort.Strings(names)

	return names
}

// call runs a tool and returns its text, and whether it was a tool error.
func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()

	res, err := cs.CallTool(testCtx(t), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}

	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}

	return text.String(), res.IsError
}

// ok runs a tool that must succeed and decodes its JSON.
func mcpOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, into any) {
	t.Helper()

	text, isErr := mcpCall(t, cs, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, text)
	}
	if err := json.Unmarshal([]byte(text), into); err != nil {
		t.Fatalf("%s result %q: %v", name, text, err)
	}
}

func errorCode(t *testing.T, text string) string {
	t.Helper()

	var e struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(text), &e); err != nil {
		t.Fatalf("tool error %q is not JSON: %v", text, err)
	}

	return e.Code
}

var (
	readTools = []string{"get_dashboard", "get_document", "get_ticket", "list_comments", "list_document_folders", "list_epics",
		"list_labels", "list_milestones", "list_sprints", "list_tickets", "list_views", "search"}
	writeTools = []string{"add_comment", "create_document_folder", "create_review_request", "create_ticket", "move_ticket",
		"prepare_attachment_upload", "remove_dashboard_piece", "remove_dashboard_project",
		"save_dashboard_piece", "save_dashboard_project", "save_document", "undo_dashboard", "update_ticket"}
)

func TestMCPRefusesACallerWithoutAValidCredential(t *testing.T) {
	f := newFeed(t)

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`

	for name, header := range map[string]http.Header{
		"no credential":     {},
		"a bogus mcpBearer": {"Authorization": {"Bearer lam_aaaaaaaaaa_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},
		"a bogus cookie":    f.cookie("not-a-session"),
		"a non-token":       {"Authorization": {"Basic Zm9vOmJhcg=="}},
		"a malformed lam":   {"Authorization": {"Bearer lam_"}},
	} {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+MCPPath, bytes.NewBufferString(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range header {
			req.Header[k] = v
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var e Error
		if resp.StatusCode != http.StatusUnauthorized || json.Unmarshal(body, &e) != nil || e.Code != "unauthorized" {
			t.Errorf("%s: status %d body %s, want 401 unauthorized in the error envelope", name, resp.StatusCode, body)
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "application/problem+json") {
			t.Errorf("%s: Content-Type %q, want the error envelope", name, resp.Header.Get("Content-Type"))
		}
	}
}

func TestMCPRevokedAndExpiredTokensAreRefused(t *testing.T) {
	f := newFeed(t)
	svc := auth.NewService(f.pool)

	made, revoked, err := svc.Create(testCtx(t), f.will.AccountID, "gone", []auth.Scope{"ticket:read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Revoke(testCtx(t), f.will.AccountID, made.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	past := time.Now().Add(-time.Hour)
	expired, err := svc.Issue(testCtx(t), f.will.AccountID, "old", []auth.Scope{"ticket:read"}, &past)
	if err != nil {
		t.Fatal(err)
	}

	for name, tok := range map[string]string{"revoked": revoked, "expired": expired} {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+MCPPath, bytes.NewBufferString(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("a %s token got %d, want 401", name, resp.StatusCode)
		}
	}
}

func TestMCPListsOnlyTheToolsATokenMayCall(t *testing.T) {
	f := newFeed(t)

	got := toolNames(t, f.agent(t, "ticket:read"))
	if strings.Join(got, ",") != strings.Join(readTools, ",") {
		t.Errorf("ticket:read sees %v, want exactly %v - no write tool", got, readTools)
	}

	got = toolNames(t, f.agent(t, "ticket:read", "ticket:write"))
	want := append(append([]string{}, readTools...), writeTools...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ticket:read + ticket:write sees %v, want %v", got, want)
	}

	// Team and project reads are their own scopes, as their endpoints are.
	got = toolNames(t, f.agent(t, "team:read", "project:read"))
	if strings.Join(got, ",") != "list_members,list_projects,list_statuses,list_teams" {
		t.Errorf("team:read + project:read sees %v", got)
	}

	// Creating a team or a project is team:write / project:write, not ticket:write.
	got = toolNames(t, f.agent(t, "team:write", "project:write"))
	if strings.Join(got, ",") != "create_project,create_team,update_project" {
		t.Errorf("team:write + project:write sees %v", got)
	}

	if got = toolNames(t, f.agent(t, "setting:read")); len(got) != 0 {
		t.Errorf("a token with no scope any tool needs sees %v, want none", got)
	}
}

func TestMCPAWriteToolCalledWithAReadOnlyTokenIsInsufficientScope(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Untouched", "")
	cs := f.agent(t, "ticket:read")

	for name, args := range map[string]map[string]any{
		"add_comment":    {"ticket_id": tk.ID, "body": "nope"},
		"update_ticket":  {"id": tk.ID, "title": "Changed"},
		"move_ticket":    {"id": tk.ID, "status": "Done"},
		"create_ticket":  {"project_id": f.project.ID, "title": "Nope"},
		"create_team":    {"name": "Nope"},
		"create_project": {"team_id": f.project.TeamID, "name": "Nope"},
		"list_teams":     {},
	} {
		text, isErr := mcpCall(t, cs, name, args)
		if !isErr || errorCode(t, text) != CodeInsufficientScope {
			t.Errorf("%s: isError %v, %s - want a tool error with code %s", name, isErr, text, CodeInsufficientScope)
		}
	}

	// Refused, not half done.
	rec := call(t, f.mux, http.MethodGet, V1+"/tickets/"+tk.ID, nil, f.willC)
	var after ticketWire
	decode(t, rec, &after)
	if after.Title != "Untouched" || after.Version != tk.Version {
		t.Errorf("the ticket changed under a refused call: %+v", after)
	}
	want(t, f.history(t, f.willC, "ticket", tk.ID), "created")
}

func TestMCPReadTools(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Fix the login redirect", "Users land on **/home**.")
	f.ticketWith(t, "Unrelated", "")
	cs := f.agent(t, "ticket:read", "team:read", "project:read")

	var got ticketDetailBody
	mcpOK(t, cs, "get_ticket", map[string]any{"id": tk.ID}, &got)
	if got.Title != "Fix the login redirect" || got.Description != "Users land on **/home**." || got.Documents == nil {
		t.Errorf("get_ticket = %+v", got)
	}

	var list page[ticketBody]
	mcpOK(t, cs, "list_tickets", map[string]any{"project_id": f.project.ID, "text": "login"}, &list)
	if len(list.Items) != 1 || list.Items[0].ID != tk.ID {
		t.Errorf("list_tickets text=login = %+v, want only %s", list.Items, tk.ID)
	}

	mcpOK(t, cs, "list_tickets", map[string]any{"team_id": f.project.TeamID}, &list)
	if len(list.Items) != 2 {
		t.Errorf("list_tickets team_id = %d tickets, want 2", len(list.Items))
	}

	var hits struct {
		Items []searchItem `json:"items"`
	}
	mcpOK(t, cs, "search", map[string]any{"q": "login"}, &hits)
	if len(hits.Items) == 0 || hits.Items[0].ID != tk.ID {
		t.Errorf("search = %+v", hits.Items)
	}

	var teams page[teamBody]
	mcpOK(t, cs, "list_teams", map[string]any{}, &teams)
	if len(teams.Items) != 1 || len(teams.Items[0].Statuses) != 3 {
		t.Errorf("list_teams = %+v", teams)
	}

	if text, isErr := mcpCall(t, cs, "get_ticket", map[string]any{"id": "00000000-0000-4000-8000-000000000000"}); !isErr || errorCode(t, text) != CodeTicketNotFound {
		t.Errorf("get_ticket of nothing: %s (isError %v), want %s", text, isErr, CodeTicketNotFound)
	}
}

// The acceptance walk: find a ticket, move it to In Progress, comment on it, edit its
// description - each seen in the activity list and live on the change feed.
func TestMCPWritesTakeTheRESTWritePath(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Fix login", "old")
	cs := f.agent(t, "ticket:read", "ticket:write")
	watcher := f.open(t, f.cookie(f.sarahC))

	var moved ticketBody
	mcpOK(t, cs, "move_ticket", map[string]any{"id": tk.ID, "status": "in progress"}, &moved)
	statuses := f.team(t).Statuses
	if moved.StatusID == nil || *moved.StatusID != statuses[1].ID {
		t.Fatalf("move_ticket by name put the ticket in %v, want In Progress %s", moved.StatusID, statuses[1].ID)
	}
	if ev := readEvent(t, watcher); ev.Type != "ticket.updated" || ev.TicketID != tk.ID || ev.ActorID != f.will.AccountID {
		t.Errorf("after move_ticket the feed said %+v", ev)
	}

	var comment commentBody
	mcpOK(t, cs, "add_comment", map[string]any{"ticket_id": tk.ID, "body": "Picking this up."}, &comment)
	if ev := readEvent(t, watcher); ev.Type != "comment.created" || ev.CommentID != comment.ID {
		t.Errorf("after add_comment the feed said %+v", ev)
	}

	var edited ticketBody
	mcpOK(t, cs, "update_ticket", map[string]any{"id": tk.ID, "description": "new **markdown**"}, &edited)
	if edited.Description != "new **markdown**" || edited.Title != "Fix login" || edited.StatusID == nil || *edited.StatusID != statuses[1].ID {
		t.Errorf("update_ticket = %+v, want the description changed and the title and status kept", edited)
	}
	if ev := readEvent(t, watcher); ev.Type != "ticket.updated" || ev.TicketID != tk.ID || ev.Version != edited.Version {
		t.Errorf("after update_ticket the feed said %+v", ev)
	}

	// The activity list a browser shows.
	want(t, f.history(t, f.sarahC, "ticket", tk.ID), "created", "status_changed", "field_changed:description")

	var thread page[commentBody]
	mcpOK(t, cs, "list_comments", map[string]any{"ticket_id": tk.ID}, &thread)
	if len(thread.Items) != 1 || thread.Items[0].Body != "Picking this up." || thread.Items[0].AuthorID == nil || *thread.Items[0].AuthorID != f.will.AccountID {
		t.Errorf("list_comments = %+v", thread.Items)
	}

	// Idempotency is the service's, reached through the tool: a retry creates nothing and
	// announces nothing.
	args := map[string]any{"project_id": f.project.ID, "title": "Once", "idempotency_key": "retry-me"}
	var first, second ticketBody
	mcpOK(t, cs, "create_ticket", args, &first)
	mcpOK(t, cs, "create_ticket", args, &second)
	if first.ID != second.ID {
		t.Errorf("a retried create made %s then %s", first.ID, second.ID)
	}
	if ev := readEvent(t, watcher); ev.Type != "ticket.created" || ev.TicketID != first.ID {
		t.Errorf("after create_ticket the feed said %+v", ev)
	}
	probe := f.ticketWith(t, "Probe", "")
	if ev := readEvent(t, watcher); ev.TicketID != probe.ID {
		t.Errorf("the replay announced %+v before the next real write", ev)
	}
}

func TestMCPAStaleWriteIsAConflictTheAgentCanRead(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")

	var doc documentBody
	mcpOK(t, cs, "save_document", map[string]any{"title": "Notes", "content": "v1", "project_id": f.project.ID}, &doc)
	if doc.Version != 1 || doc.Body["content"] != "v1" {
		t.Fatalf("created document = %+v", doc)
	}

	var saved documentBody
	mcpOK(t, cs, "save_document", map[string]any{"id": doc.ID, "content": "v2", "if_version": 1}, &saved)
	if saved.Version != 2 || saved.Body["content"] != "v2" || saved.Title != "Notes" {
		t.Errorf("edited document = %+v, want v2 at version 2 with the title kept", saved)
	}

	text, isErr := mcpCall(t, cs, "save_document", map[string]any{"id": doc.ID, "content": "v3", "if_version": 1})
	if !isErr || errorCode(t, text) != CodeDocumentConflict || !strings.Contains(text, `"current"`) {
		t.Errorf("a save at a stale version: %s (isError %v), want document_conflict carrying current", text, isErr)
	}

	var got documentDetailBody
	mcpOK(t, cs, "get_document", map[string]any{"id": doc.ID}, &got)
	if got.Body["content"] != "v2" {
		t.Errorf("the refused save changed the document: %+v", got)
	}
}

// LAM-199. A second team and a project in it, made over MCP: the REST service call, the new rows
// in the REST reads, and the change feed.
func TestMCPCreatesATeamAndAProject(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "team:read", "team:write", "project:read", "project:write")
	// ADR 0009: a new team is its creator's alone, so the creator's other tab hears of it.
	// Sarah, Will's teammate elsewhere, does not - checked at the end.
	watcher := f.open(t, f.cookie(f.willC))
	sarah := f.open(t, f.cookie(f.sarahC))

	var tm teamBody
	mcpOK(t, cs, "create_team", map[string]any{"name": "Growth"}, &tm)
	if tm.Name != "Growth" || len(tm.Statuses) != 3 {
		t.Fatalf("create_team = %+v, want the name and the three seeded statuses", tm)
	}
	if ev := readEvent(t, watcher); ev.Type != "team.updated" || ev.TeamID != tm.ID || ev.ActorID != f.will.AccountID {
		t.Errorf("after create_team the feed said %+v", ev)
	}

	var got teamWire
	decode(t, call(t, f.mux, http.MethodGet, V1+"/teams/"+tm.ID, nil, f.willC), &got)
	if got.Name != "Growth" || got.WorkspaceID != f.team(t).WorkspaceID {
		t.Errorf("REST sees the team as %+v, want it in the caller's workspace", got)
	}

	if text, isErr := mcpCall(t, cs, "create_team", map[string]any{"name": "Growth"}); !isErr || errorCode(t, text) != CodeTeamNameTaken {
		t.Errorf("a second Growth: %s (isError %v), want %s", text, isErr, CodeTeamNameTaken)
	}

	var pr projectBody
	mcpOK(t, cs, "create_project", map[string]any{"team_id": tm.ID, "name": "Runtime"}, &pr)
	if pr.TeamID != tm.ID || pr.Name != "Runtime" || pr.BoardID == nil || len(pr.Columns) != 3 {
		t.Fatalf("create_project = %+v, want it in the new team with a board of three columns", pr)
	}
	if ev := readEvent(t, watcher); ev.Type != "project.updated" || ev.ProjectID != pr.ID || ev.TeamID != tm.ID {
		t.Errorf("after create_project the feed said %+v", ev)
	}

	var projects page[projectBody]
	mcpOK(t, cs, "list_projects", map[string]any{}, &projects)
	found := false
	for _, p := range projects.Items {
		found = found || p.ID == pr.ID
	}
	if !found {
		t.Errorf("list_projects = %+v, want the new project", projects.Items)
	}

	if text, isErr := mcpCall(t, cs, "create_project", map[string]any{"team_id": "00000000-0000-4000-8000-000000000000", "name": "Lost"}); !isErr || errorCode(t, text) != CodeProjectNotFound {
		t.Errorf("a project in no team: %s (isError %v), want %s", text, isErr, CodeProjectNotFound)
	}
	expectSilence(t, sarah)
}

func TestMCPCreateTeamAndProjectNeedTheirScopes(t *testing.T) {
	f := newFeed(t)

	// ticket:write is not enough, and team:write is not project:write.
	for scope, calls := range map[auth.Scope]map[string]map[string]any{
		"ticket:write":  {"create_team": {"name": "Nope"}, "create_project": {"team_id": f.project.TeamID, "name": "Nope"}},
		"team:write":    {"create_project": {"team_id": f.project.TeamID, "name": "Nope"}},
		"project:write": {"create_team": {"name": "Nope"}},
	} {
		cs := f.agent(t, scope)
		for name, args := range calls {
			text, isErr := mcpCall(t, cs, name, args)
			if !isErr || errorCode(t, text) != CodeInsufficientScope {
				t.Errorf("%s with %s: isError %v, %s - want %s", name, scope, isErr, text, CodeInsufficientScope)
			}
		}
	}

	var teams page[teamBody]
	mcpOK(t, f.agent(t, "team:read"), "list_teams", map[string]any{}, &teams)
	if len(teams.Items) != 1 {
		t.Errorf("a refused create_team left %d teams, want 1", len(teams.Items))
	}
}

// LAM-199. The REST creates announce on the same feed, through the same publishers as the
// tools, so the creator's open browsers learn of a team or project made anywhere; a keyed
// replay does not. Since ADR 0009 nobody outside the new team hears of it.
func TestRESTTeamAndProjectCreatesAreAnnounced(t *testing.T) {
	f := newFeed(t)
	// ADR 0009: the creator's other tab hears of the new team; a teammate from another team
	// does not.
	watcher := f.open(t, f.cookie(f.willC))
	sarah := f.open(t, f.cookie(f.sarahC))

	rec := call(t, f.mux, http.MethodPost, V1+"/teams", map[string]any{"workspace_id": f.team(t).WorkspaceID, "name": "Support"}, f.willC)
	if rec.Code/100 != 2 {
		t.Fatalf("create team: %d %.300s", rec.Code, rec.Body)
	}
	var tm teamBody
	decode(t, rec, &tm)
	if ev := readEvent(t, watcher); ev.Type != "team.updated" || ev.TeamID != tm.ID || ev.ActorID != f.will.AccountID {
		t.Errorf("after POST /teams the feed said %+v", ev)
	}

	rec = call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": tm.ID, "name": "Inbox"}, f.willC)
	if rec.Code/100 != 2 {
		t.Fatalf("create project: %d %.300s", rec.Code, rec.Body)
	}
	var pr projectBody
	decode(t, rec, &pr)
	if ev := readEvent(t, watcher); ev.Type != "project.updated" || ev.ProjectID != pr.ID || ev.TeamID != tm.ID {
		t.Errorf("after POST /projects the feed said %+v", ev)
	}
	expectSilence(t, sarah)
}

// LBE-71. list_tickets with team_id covers every project of the team, not only the first page
// of them: a ticket in the team's 202nd project is listed.
func TestMCPListTicketsByTeamCoversEveryProject(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write")

	rec := call(t, f.mux, http.MethodPost, V1+"/teams", map[string]any{"workspace_id": f.team(t).WorkspaceID, "name": "Big"}, f.willC)
	if rec.Code/100 != 2 {
		t.Fatalf("create team: %d %.300s", rec.Code, rec.Body)
	}
	var tm teamBody
	decode(t, rec, &tm)

	var first, last projectBody
	for i := 0; i < 202; i++ {
		rec := call(t, f.mux, http.MethodPost, V1+"/projects", map[string]any{"team_id": tm.ID, "name": fmt.Sprintf("Big %03d", i)}, f.willC)
		if rec.Code/100 != 2 {
			t.Fatalf("create project %d: %d %.300s", i, rec.Code, rec.Body)
		}
		var pr projectBody
		decode(t, rec, &pr)
		if i == 0 {
			first = pr
		}
		last = pr
	}

	var a, b ticketBody
	mcpOK(t, cs, "create_ticket", map[string]any{"project_id": first.ID, "title": "In the first"}, &a)
	mcpOK(t, cs, "create_ticket", map[string]any{"project_id": last.ID, "title": "In the last"}, &b)

	var list page[ticketBody]
	mcpOK(t, cs, "list_tickets", map[string]any{"team_id": tm.ID}, &list)
	got := map[string]bool{}
	for _, it := range list.Items {
		got[it.ID] = true
	}
	if len(list.Items) != 2 || !got[a.ID] || !got[b.ID] || list.HasMore {
		t.Errorf("list_tickets team_id = %d tickets (has_more %v), want both, the last project's included", len(list.Items), list.HasMore)
	}
}

// LBE-56. An id argument that is not a UUID - the human ticket id, nothing, a UUID with a
// wrong character - is a 422 that names the argument, not internal_server_error.
func TestMCPRefusesAnIDThatIsNotAUUID(t *testing.T) {
	f := newFeed(t)
	tk := f.ticketWith(t, "Untouched", "")
	cs := f.agent(t, "ticket:read", "ticket:write", "team:read", "project:read", "project:write")

	var doc documentBody
	mcpOK(t, cs, "save_document", map[string]any{"title": "Notes", "project_id": f.project.ID}, &doc)

	refused := func(tool, arg string, args map[string]any) {
		t.Helper()

		text, isErr := mcpCall(t, cs, tool, args)
		var e struct {
			Code   string `json:"code"`
			Status int    `json:"status"`
			Errors []struct {
				Location string `json:"location"`
				Message  string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			t.Fatalf("%s %v: %q is not JSON: %v", tool, args, text, err)
		}
		if !isErr || e.Code != "unprocessable_entity" || e.Status != http.StatusUnprocessableEntity ||
			len(e.Errors) != 1 || e.Errors[0].Location != "arguments."+arg || !strings.Contains(e.Errors[0].Message, "UUID") {
			t.Errorf("%s %v: isError %v, %s - want unprocessable_entity at arguments.%s", tool, args, isErr, text, arg)
		}
	}

	// with is args with one more argument.
	with := func(args map[string]any, name string, v any) map[string]any {
		out := map[string]any{name: v}
		for k, a := range args {
			out[k] = a
		}

		return out
	}

	malformed := []string{"BEA-1", tk.ID[:len(tk.ID)-1] + "z"}

	// Ids a tool cannot do without: empty is refused too.
	for _, c := range []struct {
		tool, arg string
		rest      map[string]any
	}{
		{"get_ticket", "id", nil},
		{"update_ticket", "id", map[string]any{"title": "Changed"}},
		{"move_ticket", "id", map[string]any{"status": "Done"}},
		{"move_ticket", "id", map[string]any{"status_id": f.team(t).Statuses[0].ID}},
		{"get_document", "id", nil},
		{"create_ticket", "project_id", map[string]any{"title": "Nope"}},
		{"list_statuses", "team_id", nil},
		{"list_labels", "team_id", nil},
		{"list_views", "team_id", nil},
		{"list_sprints", "project_id", nil},
		{"list_milestones", "project_id", nil},
		{"list_epics", "project_id", nil},
		{"list_document_folders", "project_id", nil},
		{"update_project", "id", map[string]any{"name": "Changed"}},
		{"create_project", "team_id", map[string]any{"name": "Nope"}},
		{"save_dashboard_project", "project_id", nil},
		{"create_document_folder", "project_id", map[string]any{"name": "Nope"}},
		{"create_review_request", "document_id", map[string]any{"region_start": 0, "region_end": 1, "body": "x",
			"reviewer_ids": []string{f.sarah.AccountID}}},
	} {
		for _, id := range append([]string{""}, malformed...) {
			refused(c.tool, c.arg, with(c.rest, c.arg, id))
		}
	}
	refused("create_review_request", "reviewer_ids", map[string]any{"document_id": doc.ID, "region_start": 0, "region_end": 1,
		"body": "x", "reviewer_ids": []string{""}})
	if text, isErr := mcpCall(t, cs, "add_comment", map[string]any{"ticket_id": "", "body": "x"}); !isErr || errorCode(t, text) != "unprocessable_entity" {
		t.Errorf("add_comment on nothing: %s (isError %v), want unprocessable_entity", text, isErr)
	}

	// Ids that may be left out, where empty is the same as leaving it out.
	create := map[string]any{"project_id": f.project.ID, "title": "Nope"}
	update := map[string]any{"id": tk.ID, "title": "Changed"}
	move := map[string]any{"id": tk.ID, "status": "Done"}
	for _, id := range malformed {
		for _, arg := range []string{"status_id", "assignee_id", "epic_id"} {
			refused("create_ticket", arg, with(create, arg, id))
		}
		for _, arg := range []string{"assignee_id", "epic_id"} {
			refused("update_ticket", arg, with(update, arg, id))
		}
		refused("move_ticket", "status_id", map[string]any{"id": tk.ID, "status_id": id})
		refused("move_ticket", "before_id", with(move, "before_id", id))
		refused("move_ticket", "after_id", with(move, "after_id", id))
		refused("add_comment", "ticket_id", map[string]any{"ticket_id": id, "body": "x"})
		refused("add_comment", "document_id", map[string]any{"document_id": id, "body": "x"})
		refused("save_document", "id", map[string]any{"id": id, "title": "Changed"})
		refused("save_document", "folder_id", map[string]any{"id": doc.ID, "folder_id": id})
		for _, arg := range []string{"project_id", "team_id"} {
			refused("save_document", arg, map[string]any{"title": "Nope", arg: id})
		}
		refused("save_document", "folder_id", map[string]any{"title": "Nope", "project_id": f.project.ID, "folder_id": id})
	}

	// Still the words the tools take in place of an id.
	var after ticketBody
	mcpOK(t, cs, "update_ticket", map[string]any{"id": strings.ToUpper(tk.ID), "assignee_id": "me", "epic_id": "none"}, &after)
	if after.Title != "Untouched" || after.AssigneeID == nil || *after.AssigneeID != f.will.AccountID {
		t.Errorf("after the refusals update_ticket = %+v, want the title kept and will assigned", after)
	}
	mcpOK(t, cs, "update_ticket", map[string]any{"id": tk.ID, "assignee_id": "none"}, &after)
	if after.AssigneeID != nil {
		t.Errorf("assignee_id none left %v", *after.AssigneeID)
	}
}

// LBE-62. A neighbour that is not in the target column is refused at the argument that was
// sent, so an agent fixing its call changes the right one.
func TestMCPMoveNamesTheNeighbourArgumentThatWasSent(t *testing.T) {
	f := newFeed(t)
	a, b := f.ticketWith(t, "A", ""), f.ticketWith(t, "B", "")
	cs := f.agent(t, "ticket:read", "ticket:write")

	for _, arg := range []string{"before_id", "after_id"} {
		text, isErr := mcpCall(t, cs, "move_ticket", map[string]any{"id": a.ID, "status": "Done", arg: b.ID})
		var e struct {
			Code   string `json:"code"`
			Status int    `json:"status"`
			Errors []struct {
				Location string `json:"location"`
			} `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			t.Fatalf("%s: %q is not JSON: %v", arg, text, err)
		}
		if !isErr || e.Code != CodeNeighbourNotFound || e.Status != http.StatusUnprocessableEntity ||
			len(e.Errors) != 1 || e.Errors[0].Location != "arguments."+arg {
			t.Errorf("%s: isError %v, %s - want %s at arguments.%s", arg, isErr, text, CodeNeighbourNotFound, arg)
		}
	}
}

// LBE-60. Arguments that do not fit a tool's input schema - one missing, one of the wrong
// type, one the tool does not have - are a JSON tool error like any other, for every tool.
func TestMCPArgumentsThatDoNotFitTheSchemaAreALocated422(t *testing.T) {
	f := newFeed(t)
	cs := f.agent(t, "ticket:read", "ticket:write", "team:read", "team:write", "project:read", "project:write")

	refused := func(tool string, args any, want ...string) {
		t.Helper()

		res, err := cs.CallTool(testCtx(t), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s %v: protocol error: %v", tool, args, err)
		}
		if len(res.Content) != 1 {
			t.Fatalf("%s %v: %d content blocks, want 1", tool, args, len(res.Content))
		}
		text := res.Content[0].(*mcp.TextContent).Text

		var e struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
			Status int    `json:"status"`
			Errors []struct {
				Location string `json:"location"`
				Message  string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			t.Errorf("%s %v: %q is not JSON: %v", tool, args, text, err)
			return
		}

		got := make([]string, len(e.Errors))
		for i, d := range e.Errors {
			got[i] = d.Location + ": " + d.Message
		}
		if !res.IsError || e.Code != "unprocessable_entity" || e.Status != http.StatusUnprocessableEntity || e.Detail == "" ||
			strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s %v: isError %v, %s - want unprocessable_entity with %q", tool, args, res.IsError, text, want)
		}
	}

	list, err := cs.ListTools(testCtx(t), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(list.Tools) < len(readTools)+len(writeTools) {
		t.Fatalf("only %d tools listed", len(list.Tools))
	}
	for _, tool := range list.Tools {
		var schema struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		raw, _ := json.Marshal(tool.InputSchema)
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s schema: %v", tool.Name, err)
		}

		missing := func(except string) []string {
			var out []string
			for _, name := range schema.Required {
				if name != except {
					out = append(out, "arguments."+name+": required")
				}
			}

			return out
		}
		sorted := func(s []string) []string {
			sort.Strings(s)
			return s
		}

		if len(schema.Required) > 0 {
			refused(tool.Name, map[string]any{}, sorted(missing(""))...)
		}
		refused(tool.Name, map[string]any{"nonsense": "x"},
			sorted(append(missing(""), "arguments.nonsense: unexpected argument"))...)
		for name, p := range schema.Properties {
			if p.Type == "string" {
				refused(tool.Name, map[string]any{name: 12345},
					sorted(append(missing(name), "arguments."+name+": expected string"))...)
			}
		}
	}

	// The ticket's three, and values inside a list or a map.
	refused("add_comment", map[string]any{}, "arguments.body: required")
	refused("get_ticket", map[string]any{"id": 12345}, "arguments.id: expected string")
	refused("create_ticket", map[string]any{"project_id": f.project.ID, "title": "x", "priority": "high"},
		"arguments.priority: unexpected argument")
	refused("create_ticket", map[string]any{"project_id": f.project.ID, "title": "x", "label_ids": []any{"a", 2}},
		"arguments.label_ids[1]: expected string")
	refused("create_ticket", map[string]any{"project_id": f.project.ID, "title": "x", "label_ids": "a"},
		"arguments.label_ids: expected array")
	refused("save_document", map[string]any{"fields": map[string]any{"summary": true}},
		"arguments.fields.summary: expected string")
	refused("list_teams", map[string]any{"limit": 1.5}, "arguments.limit: expected integer")
	// An integer to the schema, but not one the server can hold.
	refused("list_teams", map[string]any{"limit": 1e30}, "arguments.limit: out of range")
	refused("get_ticket", []any{"x"}, "arguments: expected object")

	// What fitted before still does: no arguments at all, null for an optional list, 2.0 as an integer.
	var teams struct {
		Items []teamBody `json:"items"`
	}
	mcpOK(t, cs, "list_teams", nil, &teams)
	mcpOK(t, cs, "list_teams", map[string]any{"limit": json.RawMessage("2.0")}, &teams)
	var tk ticketBody
	mcpOK(t, cs, "create_ticket", map[string]any{"project_id": f.project.ID, "title": "x", "label_ids": nil}, &tk)

	// The scope comes first: a tool the token may not call says so whatever the arguments.
	text, isErr := mcpCall(t, f.agent(t, "ticket:read"), "add_comment", map[string]any{})
	if !isErr || errorCode(t, text) != CodeInsufficientScope {
		t.Errorf("add_comment without its scope: %s (isError %v), want %s", text, isErr, CodeInsufficientScope)
	}
}
