package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// ADR 0009: team invites. Registration gives no team; a code read by an owner or admin
// joins a person as a member; replacing it kills the old one; wrong guesses are throttled;
// a join reaches an open socket without a reconnect.

type inviteWire struct {
	TeamID string `json:"team_id"`
	Code   string `json:"code"`
}

type joinedTeamWire struct {
	teamWire
	MyRole *string `json:"my_role"`
}

// inviteCode reads the team's code as cookie, which must be an owner or admin.
func inviteCode(t *testing.T, mux *http.ServeMux, cookie, teamID string) string {
	t.Helper()

	rec := call(t, mux, http.MethodGet, V1+"/teams/"+teamID+"/invite-code", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("read invite code: status %d, body %s", rec.Code, rec.Body)
	}

	var out inviteWire
	decode(t, rec, &out)

	return out.Code
}

// joinTeam puts joinerCookie's account in the team through the real flow: the owner reads
// the code, the joiner enters it. Tests that need a second person in a team use it, so
// the fixture is the feature rather than a row written around it.
func joinTeam(t *testing.T, mux *http.ServeMux, ownerCookie, teamID, joinerCookie string) {
	t.Helper()

	rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": inviteCode(t, mux, ownerCookie, teamID)}, joinerCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("join team: status %d, body %s", rec.Code, rec.Body)
	}
}

func listTeamIDs(t *testing.T, mux *http.ServeMux, cookie string) []string {
	t.Helper()

	rec := call(t, mux, http.MethodPost, V1+"/teams/list", map[string]any{"limit": 100}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("list teams: status %d, body %s", rec.Code, rec.Body)
	}

	var page pageWire[joinedTeamWire]
	decode(t, rec, &page)

	ids := make([]string, len(page.Items))
	for i, tm := range page.Items {
		ids[i] = tm.ID
	}

	return ids
}

func TestARegistrationJoinsNoTeam(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	createProject(t, mux, willC, team.ID, "Core")

	sarah, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")
	if sarah.WorkspaceID != will.WorkspaceID {
		t.Fatalf("sarah joined workspace %s, want the existing %s", sarah.WorkspaceID, will.WorkspaceID)
	}

	if ids := listTeamIDs(t, mux, sarahC); len(ids) != 0 {
		t.Errorf("a new account lists teams %v, want none", ids)
	}
	rec := call(t, mux, http.MethodPost, V1+"/projects/list", map[string]any{"limit": 100}, sarahC)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), team.ID) {
		t.Errorf("a new account's project list: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, mux, http.MethodGet, V1+"/teams/"+team.ID, nil, sarahC); rec.Code != http.StatusNotFound {
		t.Errorf("a new account reading a team it is not in: %d, want 404", rec.Code)
	}

	// It can still make its own team, and owns it.
	own := call(t, mux, http.MethodPost, V1+"/teams", map[string]any{"workspace_id": sarah.WorkspaceID, "name": "Sarah's"}, sarahC)
	var mine joinedTeamWire
	decode(t, own, &mine)
	if own.Code/100 != 2 || mine.MyRole == nil || *mine.MyRole != "owner" {
		t.Errorf("create own team: %d my_role %v", own.Code, mine.MyRole)
	}
}

func TestJoiningByCodeMakesAMemberAndShowsTheTeam(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	_, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")

	code := inviteCode(t, mux, willC, team.ID)
	if !regexp.MustCompile(`^[23456789ABCDEFGHJKMNPQRSTUVWXYZ]{5}-[23456789ABCDEFGHJKMNPQRSTUVWXYZ]{5}$`).MatchString(code) {
		t.Fatalf("code %q is not two groups of five from the alphabet", code)
	}
	if again := inviteCode(t, mux, willC, team.ID); again != code {
		t.Errorf("a second read gave %q, want the same %q", again, code)
	}

	// Any case, spaces and dashes.
	typed := strings.ToLower(code[:3]) + " " + code[3:5] + "--" + strings.ToLower(code[6:])
	rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": typed}, sarahC)
	var joined joinedTeamWire
	decode(t, rec, &joined)
	if rec.Code != http.StatusOK || joined.ID != team.ID || joined.MyRole == nil || *joined.MyRole != "member" {
		t.Fatalf("join: %d %s", rec.Code, rec.Body)
	}
	if ids := listTeamIDs(t, mux, sarahC); len(ids) != 1 || ids[0] != team.ID {
		t.Errorf("after joining, sarah lists %v", ids)
	}

	// A member cannot read the code, with a stable 403.
	rec = call(t, mux, http.MethodGet, V1+"/teams/"+team.ID+"/invite-code", nil, sarahC)
	if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeNotTeamAdmin {
		t.Errorf("a member reading the code: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, mux, http.MethodPost, V1+"/teams/"+team.ID+"/invite-code/replace", nil, sarahC)
	if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeNotTeamAdmin {
		t.Errorf("a member replacing the code: %d %s", rec.Code, rec.Body)
	}

	// Joining again, and the owner entering their own code: success, role unchanged.
	rec = call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": code}, sarahC)
	decode(t, rec, &joined)
	if rec.Code != http.StatusOK || *joined.MyRole != "member" {
		t.Errorf("join twice: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": code}, willC)
	decode(t, rec, &joined)
	if rec.Code != http.StatusOK || *joined.MyRole != "owner" {
		t.Errorf("the owner entering the code: %d %s", rec.Code, rec.Body)
	}

	// The code appears in no team body.
	for _, path := range []string{V1 + "/teams/" + team.ID} {
		if rec := call(t, mux, http.MethodGet, path, nil, willC); strings.Contains(rec.Body.String(), code[:5]) {
			t.Errorf("%s carries the invite code: %s", path, rec.Body)
		}
	}
}

func TestANonMemberCannotLearnTheTeamExistsFromItsCode(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	_, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")

	missing := "00000000-0000-4000-8000-0000000000aa"
	for _, tc := range []struct{ method, suffix string }{
		{http.MethodGet, "/invite-code"},
		{http.MethodPost, "/invite-code/replace"},
	} {
		real := call(t, mux, tc.method, V1+"/teams/"+team.ID+tc.suffix, nil, sarahC)
		none := call(t, mux, tc.method, V1+"/teams/"+missing+tc.suffix, nil, sarahC)
		if real.Code != http.StatusNotFound || errCode(t, real) != CodeTeamNotFound ||
			real.Code != none.Code || errCode(t, real) != errCode(t, none) {
			t.Errorf("%s %s by a non-member: %d %s; for a missing team %d %s", tc.method, tc.suffix, real.Code, real.Body, none.Code, none.Body)
		}
	}
}

func TestReplacingTheCodeStopsTheOldOneAtOnce(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	_, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")

	old := inviteCode(t, mux, willC, team.ID)
	rec := call(t, mux, http.MethodPost, V1+"/teams/"+team.ID+"/invite-code/replace", nil, willC)
	var fresh inviteWire
	decode(t, rec, &fresh)
	if rec.Code != http.StatusOK || fresh.Code == old || fresh.TeamID != team.ID {
		t.Fatalf("replace: %d %s", rec.Code, rec.Body)
	}
	if now := inviteCode(t, mux, willC, team.ID); now != fresh.Code {
		t.Errorf("read after replace = %s, want %s", now, fresh.Code)
	}

	// The replaced code, a malformed one and one never issued: one answer.
	for _, code := range []string{old, "not a code", "ZZZZZ-ZZZZZ", ""} {
		rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": code}, sarahC)
		if rec.Code != http.StatusNotFound || errCode(t, rec) != CodeInviteCodeNotFound {
			t.Errorf("join %q: %d %s", code, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), team.ID) {
			t.Errorf("a failed join named the team: %s", rec.Body)
		}
	}

	if rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": fresh.Code}, sarahC); rec.Code != http.StatusOK {
		t.Errorf("join with the new code: %d %s", rec.Code, rec.Body)
	}
}

func TestWrongCodesAreThrottledPerAccount(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	_, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")
	_, carolC := registerNamed(t, mux, "carol@example.com", "Carol Diaz")
	code := inviteCode(t, mux, willC, team.ID)

	for i := range joinGuessLimit {
		if rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": "ZZZZZ-ZZZZZ"}, sarahC); rec.Code != http.StatusNotFound {
			t.Fatalf("guess %d: %d, want 404", i+1, rec.Code)
		}
	}

	// Now even the right code waits, with Retry-After.
	rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": code}, sarahC)
	if rec.Code != http.StatusTooManyRequests || errCode(t, rec) != CodeInviteCodeThrottled {
		t.Fatalf("after %d misses: %d %s", joinGuessLimit, rec.Code, rec.Body)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q", ra)
	}

	// Per account: carol is not held up by sarah's guesses.
	if rec := call(t, mux, http.MethodPost, V1+"/teams/join", map[string]any{"code": code}, carolC); rec.Code != http.StatusOK {
		t.Errorf("another account: %d %s", rec.Code, rec.Body)
	}
}

func TestTheThrottleWindowSlides(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	j := newJoinThrottle()
	j.now = func() time.Time { return now }

	for range joinGuessLimit {
		j.miss("a")
		now = now.Add(time.Minute)
	}
	// Ten misses at 12:00 to 12:09; it is 12:10, and the 12:00 one has just aged out.
	if w := j.wait("a"); w != 0 {
		t.Errorf("at 12:10 wait = %v, want 0", w)
	}
	j.miss("a")
	if w := j.wait("a"); w != time.Minute {
		t.Errorf("after an eleventh miss wait = %v, want 1m (until the 12:01 one ages out)", w)
	}
	if w := j.wait("b"); w != 0 {
		t.Errorf("another account waits %v", w)
	}

	now = now.Add(time.Hour)
	j.wait("a")
	if len(j.misses) != 0 {
		t.Errorf("an hour later the throttle still holds %d accounts", len(j.misses))
	}
}

func TestTheInviteRoutesAreSessionOnly(t *testing.T) {
	f := newFeed(t)
	team := createTeam(t, f.mux, f.willC, f.will.WorkspaceID, "Tokens")
	header := f.tokenHeader(t, "team:read", "team:write")

	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, V1 + "/teams/" + team.ID + "/invite-code", nil},
		{http.MethodPost, V1 + "/teams/" + team.ID + "/invite-code/replace", nil},
		{http.MethodPost, V1 + "/teams/join", map[string]any{"code": "ZZZZZ-ZZZZZ"}},
	} {
		rec := call(t, f.mux, tc.method, tc.path, tc.body, "", "Authorization", header.Get("Authorization"))
		if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeInsufficientScope {
			t.Errorf("%s %s with a token: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

// A join takes effect on a socket that is already open: the joiner's own connection gets
// team.joined, and the team's next event reaches it with no reconnect. Before the join it
// heard nothing of the team.
func TestAJoinReachesAnOpenSocketWithoutAReconnect(t *testing.T) {
	f := newFeed(t)
	team := createTeam(t, f.mux, f.willC, f.will.WorkspaceID, "Joinable")
	project := createProject(t, f.mux, f.willC, team.ID, "Joinable Core")

	_, danaC := registerNamed(t, f.mux, "dana@example.com", "Dana Park")
	dana := f.open(t, f.cookie(danaC))

	// Before: a write in the team says nothing to dana.
	rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{
		"project_id": project.ID, "title": "before", "description": "", "status_id": nil, "assignee_id": nil,
	}, f.willC)
	if rec.Code/100 != 2 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}

	joinTeam(t, f.mux, f.willC, team.ID, danaC)

	ev := readEventAny(t, dana)
	if ev.Type != "team.joined" || ev.TeamID != team.ID {
		t.Fatalf("dana's first event = %+v, want team.joined for %s (nothing from before the join)", ev, team.ID)
	}

	ticket := f.createIn(t, f.willC, project.ID, "after")
	ev = readEvent(t, dana)
	if ev.Type != "ticket.created" || ev.TicketID != ticket.ID {
		t.Errorf("after joining, dana got %+v, want ticket.created %s", ev, ticket.ID)
	}
}

// createIn is create for a project other than the feed's own.
func (f feed) createIn(t *testing.T, cookie, projectID, title string) ticketWire {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{
		"project_id": projectID, "title": title, "description": "", "status_id": nil, "assignee_id": nil,
	}, cookie)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create ticket: status %d, body %s", rec.Code, rec.Body)
	}

	var out ticketWire
	decode(t, rec, &out)

	return out
}

// Deleting a team's only owner promotes the earliest admin, otherwise the earliest member.
func TestDeletingTheOnlyOwnerPromotesTheEarliestMember(t *testing.T) {
	mux, pool := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	team := createTeam(t, mux, willC, will.WorkspaceID, "Platform")
	sarah, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")
	_, carolC := registerNamed(t, mux, "carol@example.com", "Carol Diaz")
	joinTeam(t, mux, willC, team.ID, sarahC)
	joinTeam(t, mux, willC, team.ID, carolC)

	if rec := call(t, mux, http.MethodDelete, V1+"/accounts/me", nil, willC); rec.Code >= 300 {
		t.Fatalf("delete will: %d %s", rec.Code, rec.Body)
	}

	var role string
	if err := pool.QueryRow(context.Background(),
		`SELECT role FROM team_member WHERE team_id = $1::uuid AND account_id = $2::uuid`, team.ID, sarah.AccountID).Scan(&role); err != nil {
		t.Fatalf("read role: %v", err)
	}
	if role != "owner" {
		t.Errorf("the earliest member's role = %s, want owner", role)
	}
	if code := inviteCode(t, mux, sarahC, team.ID); code == "" {
		t.Error("the new owner cannot read the code")
	}
}

// errCode is the envelope's code, "" when the body is not an error.
func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()

	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)

	return p.Code
}

// expectSilence fails if anything arrives on c within a short wait. Reading past a
// deadline closes the socket, so call it last on a connection.
func expectSilence(t *testing.T, c *websocket.Conn) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	if _, data, err := c.Read(ctx); err == nil {
		t.Errorf("expected nothing on this socket, got %s", data)
	}
}

// The members list is the caller and the people who share a team with them; the `team`
// filter narrows it to one team, and a team the caller is not in names nobody.
func TestTheMembersListIsTeammates(t *testing.T) {
	mux, _ := registrationMux(t, false)
	will, willC := registerNamed(t, mux, "will@example.com", "Will Barr")
	sarah, sarahC := registerNamed(t, mux, "sarah@example.com", "Sarah Okafor")
	carol, carolC := registerNamed(t, mux, "carol@example.com", "Carol Diaz")
	ours := createTeam(t, mux, willC, will.WorkspaceID, "Ours")
	theirs := createTeam(t, mux, carolC, carol.WorkspaceID, "Theirs")
	joinTeam(t, mux, willC, ours.ID, sarahC)

	ids := func(cookie string, body map[string]any) []string {
		t.Helper()
		rec := call(t, mux, http.MethodPost, V1+"/members/list", body, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("members: %d %s", rec.Code, rec.Body)
		}
		var page pageWire[struct {
			AccountID string `json:"account_id"`
		}]
		decode(t, rec, &page)
		var out []string
		for _, m := range page.Items {
			out = append(out, m.AccountID)
		}
		sort.Strings(out)
		return out
	}
	want := func(accounts ...string) []string {
		sort.Strings(accounts)
		return accounts
	}
	team := func(id string) map[string]any {
		return map[string]any{"filter": map[string]any{"op": "and", "conditions": []any{map[string]any{"field": "team", "op": "eq", "value": id}}}}
	}

	if got := ids(willC, map[string]any{}); strings.Join(got, ",") != strings.Join(want(will.AccountID, sarah.AccountID), ",") {
		t.Errorf("will's members = %v, want will and sarah", got)
	}
	if got := ids(carolC, map[string]any{}); strings.Join(got, ",") != carol.AccountID {
		t.Errorf("carol's members = %v, want carol alone", got)
	}
	if got := ids(willC, team(ours.ID)); len(got) != 2 {
		t.Errorf("will's members of Ours = %v, want two", got)
	}
	if got := ids(willC, team(theirs.ID)); len(got) != 0 {
		t.Errorf("will's members of a team he is not in = %v, want none", got)
	}
}
