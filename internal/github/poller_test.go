package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/dbtest"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/migrate"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"
	"github.com/Willpatbarr/LaminarFlow-Backend/migrations"

	"github.com/jackc/pgx/v5/pgxpool"
)

var testDatabaseURL string

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx := context.Background()

	dsn, cleanup, err := dbtest.Create(ctx)
	if errors.Is(err, dbtest.ErrNoDatabase) {
		return m.Run()
	}
	if err != nil {
		log.Printf("%v", err)
		return 1
	}
	defer cleanup()
	testDatabaseURL = dsn

	loaded, err := migrate.Load(migrations.FS)
	if err != nil {
		log.Printf("load migrations: %v", err)
		return 1
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Printf("connect: %v", err)
		return 1
	}
	defer pool.Close()
	if _, err := migrate.Up(ctx, pool, loaded); err != nil {
		log.Printf("apply migrations: %v", err)
		return 1
	}

	return m.Run()
}

const repo = "o/r"

// hub is a pretend GitHub with one repository. Lists are newest first, as GitHub's are.
type hub struct {
	pushes  []map[string]any
	pulls   []map[string]any
	commits []map[string]any
	between []map[string]any // what a compare answers, oldest first; nil is a 404
	runs    []map[string]any
	reviews []map[string]any // of every pull request, oldest first

	status   int // when set, every request is answered with it
	requests int
	fresh    int // requests not answered 304
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.requests++
	if h.status != 0 {
		w.WriteHeader(h.status)
		return
	}

	var body any
	switch path := strings.TrimPrefix(r.URL.Path, "/repos/"+repo); {
	case path == "":
		body = map[string]any{"default_branch": "main"}
	case path == "/activity":
		body = h.pushes
	case path == "/pulls":
		body = h.pulls
	case strings.HasPrefix(path, "/pulls/") && strings.HasSuffix(path, "/reviews"):
		body = h.reviews
	case path == "/commits":
		body = h.commits
	case path == "/actions/runs":
		body = map[string]any{"workflow_runs": h.runs}
	case strings.HasPrefix(path, "/compare/") && h.between != nil:
		body = map[string]any{"commits": h.between}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}

	raw, _ := json.Marshal(body)
	if string(raw) == "null" {
		raw = []byte("[]")
	}
	etag := fmt.Sprintf("%q", fmt.Sprint(len(raw), string(raw)))
	etag = `"` + strings.ReplaceAll(etag, `"`, "") + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.fresh++
	w.Header().Set("ETag", etag)
	_, _ = w.Write(raw)
}

var clock = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func at(minute int) time.Time { return clock.Add(time.Duration(minute) * time.Minute) }

func pushed(id int, branch, sha string) map[string]any {
	return map[string]any{"id": id, "ref": "refs/heads/" + branch, "after": sha, "activity_type": "push", "timestamp": at(id)}
}

func commit(sha, message string, minute int) map[string]any {
	return map[string]any{"sha": sha, "html_url": "https://github.com/o/r/commit/" + sha,
		"commit": map[string]any{"message": message, "committer": map[string]any{"date": at(minute)}}}
}

func pull(number int, title, branch, sha, from string, minute int, more map[string]any) map[string]any {
	out := map[string]any{"number": number, "title": title, "state": "open", "html_url": fmt.Sprintf("https://github.com/o/r/pull/%d", number),
		"created_at": at(minute), "updated_at": at(minute),
		"head": map[string]any{"ref": branch, "sha": sha, "repo": map[string]any{"full_name": from}}}
	for k, v := range more {
		out[k] = v
	}

	return out
}

func ciRun(id int, sha, status, conclusion string, minute int) map[string]any {
	return map[string]any{"id": id, "run_attempt": 1, "name": "CI", "head_sha": sha, "status": status, "conclusion": conclusion,
		"html_url": fmt.Sprintf("https://github.com/o/r/actions/runs/%d", id), "created_at": at(id), "updated_at": at(minute)}
}

// review is made now, so after the repository was followed.
func review(id int, who, state, association string) map[string]any {
	return map[string]any{"id": id, "state": state, "author_association": association, "user": map[string]any{"login": who},
		"submitted_at": time.Now().Add(time.Duration(id) * time.Minute)}
}

type world struct {
	pool    *pgxpool.Pool
	hub     *hub
	poller  *Poller
	tickets *ticket.Service
	me      string
	team    string
	project string
	todo    string
	doing   string
	review  string
	done    string

	announced []string // what the poller told clients: ticket ids
	refreshed []string // and whose GitHub status it said changed
	via       []string // what each of their log entries was made through
}

func (w *world) GitHubUpdated(_ context.Context, _ string, t ticket.Ticket) {
	w.refreshed = append(w.refreshed, t.ID)
}

func (w *world) TicketMoved(_ context.Context, _ string, t ticket.Ticket, _ []ticket.Ticket) {
	w.announced = append(w.announced, t.ID)
	for _, e := range t.Activity {
		if e.ViaTokenLabel == nil || e.ViaTokenID != nil {
			w.via = append(w.via, "wrong")
			continue
		}
		w.via = append(w.via, *e.ViaTokenLabel)
	}
}

// newWorld is one team of the polling account's with project LBE, and another team it is
// not in with project OUT.
func newWorld(t *testing.T) *world {
	t.Helper()
	if testDatabaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testDatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	w := &world{pool: pool, hub: &hub{}, tickets: ticket.NewService(pool)}
	for _, table := range []string{"github_feed", "github_run", "team", "account"} {
		w.exec(t, `DELETE FROM `+table)
	}

	ws := w.one(t, `SELECT id::text FROM workspace WHERE name = 'Default'`)
	w.me = w.one(t, `INSERT INTO account (email, password_hash, display_name) VALUES ('Me@example.test', 'h', 'Me') RETURNING id::text`)
	w.team = w.one(t, `INSERT INTO team (workspace_id, name) VALUES ($1::uuid, 'Mine') RETURNING id::text`, ws)
	other := w.one(t, `INSERT INTO team (workspace_id, name) VALUES ($1::uuid, 'Not mine') RETURNING id::text`, ws)
	w.exec(t, `INSERT INTO workspace_member (workspace_id, account_id, role) VALUES ($1::uuid, $2::uuid, 'member')`, ws, w.me)
	w.exec(t, `INSERT INTO team_member (team_id, account_id, role) VALUES ($1::uuid, $2::uuid, 'member')`, w.team, w.me)

	status := func(name, category string, position int) string {
		return w.one(t, `INSERT INTO status (team_id, name, color, position, category) VALUES ($1::uuid, $2, 'blue', $3, $4) RETURNING id::text`,
			w.team, name, position, category)
	}
	w.todo, w.doing = status("To Do", "not_started", 1), status("In Progress", "in_progress", 2)
	w.review, w.done = status("In Review", "in_progress", 3), status("Done", "done", 4)

	w.project = w.one(t, `INSERT INTO project (team_id, name, key) VALUES ($1::uuid, 'Backend', 'LBE') RETURNING id::text`, w.team)
	outside := w.one(t, `INSERT INTO project (team_id, name, key) VALUES ($1::uuid, 'Outside', 'OUT') RETURNING id::text`, other)
	w.exec(t, `INSERT INTO ticket (project_id, title, number) VALUES ($1::uuid, 'Hidden', 1)`, outside)

	srv := httptest.NewServer(w.hub)
	t.Cleanup(srv.Close)
	w.poller = NewPoller(NewClient(srv.URL, "t"), NewService(pool), w.tickets, account.NewService(pool), w, []string{repo}, "me@EXAMPLE.test")

	return w
}

func (w *world) one(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s string
	if err := w.pool.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}

	return s
}

func (w *world) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// ticket files one in To Do and returns its id. The first is LBE-1.
func (w *world) ticket(t *testing.T) string {
	t.Helper()
	tk, err := w.tickets.Create(context.Background(), w.me, ticket.CreateParams{ProjectID: w.project, Title: "Work", StatusID: &w.todo})
	if err != nil {
		t.Fatal(err)
	}

	return tk.ID
}

func (w *world) poll(t *testing.T) time.Duration {
	t.Helper()
	wait := w.poller.Poll(context.Background())
	for about, msg := range w.poller.said {
		if msg != "" {
			t.Fatalf("poll: %s: %s", about, msg)
		}
	}

	return wait
}

// triggers is a ticket's events in order; the quiet ones, which no rule was asked about, are
// left out unless all.
func (w *world) triggers(t *testing.T, ticketID string, all bool) []string {
	t.Helper()
	rows, err := w.pool.Query(context.Background(),
		`SELECT trigger FROM github_event WHERE ticket_id = $1::uuid AND ($2 OR outcome IS NOT NULL) ORDER BY occurred_at, key`, ticketID, all)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}

	return out
}

func want(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestATicketFollowsItsWork(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t) // the repository is empty when first read
	w.exec(t, `UPDATE github_feed SET first_read_at = $1`, at(0))

	w.hub.pushes = []map[string]any{pushed(1, "fix/lbe-1", "aaa")}
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed")

	w.hub.pulls = []map[string]any{pull(7, "One lock", "fix/lbe-1", "aaa", repo, 2, nil)}
	w.hub.runs = []map[string]any{ciRun(3, "aaa", "in_progress", "", 3)}
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed", "pull_opened")

	w.hub.runs = []map[string]any{ciRun(3, "aaa", "completed", "failure", 5)}
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed", "pull_opened", "ci_failed")

	// A second push: the link moves to the new commit, and the branch is not new again.
	w.hub.pushes = []map[string]any{pushed(6, "fix/lbe-1", "bbb"), pushed(1, "fix/lbe-1", "aaa")}
	w.hub.pulls = []map[string]any{pull(7, "One lock", "fix/lbe-1", "bbb", repo, 2, map[string]any{"updated_at": at(6)})}
	w.hub.runs = []map[string]any{ciRun(7, "bbb", "completed", "success", 8), ciRun(3, "aaa", "completed", "failure", 5)}
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed", "pull_opened", "ci_failed", "ci_passed")

	w.hub.pulls = []map[string]any{pull(7, "One lock", "fix/lbe-1", "bbb", repo, 2,
		map[string]any{"state": "closed", "updated_at": at(9), "closed_at": at(9), "merged_at": at(9)})}
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed", "pull_opened", "ci_failed", "ci_passed", "pull_merged")

	if got := w.one(t, `SELECT state || ' ' || head_sha FROM github_link WHERE kind = 'pull'`); got != "merged bbb" {
		t.Errorf("pull link = %q", got)
	}
}

// Connecting a repository links what is there and announces none of it.
func TestTheFirstReadIsQuiet(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, nil)}
	w.hub.commits = []map[string]any{commit("ccc", "Old work (LBE-1)", 0)}
	w.hub.runs = []map[string]any{ciRun(3, "aaa", "completed", "success", 4)}
	w.poll(t)

	want(t, w.triggers(t, id, false))
	want(t, w.triggers(t, id, true), "branch_pushed", "pull_opened", "ci_passed", "landed")
	if n := w.one(t, `SELECT count(*)::text FROM github_link WHERE ticket_id = $1::uuid`, id); n != "3" {
		t.Errorf("%s links, want 3", n)
	}
}

// Direct merges: a branch's older commits sit below the last commit read in GitHub's list,
// so they are found by asking what lies between.
func TestLandedCommitsAreFoundWhateverTheirDate(t *testing.T) {
	w := newWorld(t)
	first, second := w.ticket(t), w.ticket(t)
	base := commit("base", "Start", 50)
	w.hub.commits = []map[string]any{base}
	w.poll(t)

	older, merge := commit("old", "One lock (LBE-1)", 10), commit("merge", "Merge x\n\nCloses LBE-2", 60)
	w.hub.commits = []map[string]any{merge, base, older}
	w.hub.between = []map[string]any{older, merge}
	w.poll(t)
	want(t, w.triggers(t, first, false), "landed")
	want(t, w.triggers(t, second, false), "landed")
	if got := w.one(t, `SELECT string_agg(closing::text, ',' ORDER BY occurred_at) FROM github_event`); got != "false,true" {
		t.Errorf("closing = %s", got)
	}

	// main is force-pushed: the cursor is gone, and the same work has new shas.
	w.hub.commits, w.hub.between = []map[string]any{commit("new", "One lock (LBE-1)", 10)}, nil
	w.poll(t)
	want(t, w.triggers(t, first, false), "landed")
}

func TestStrangersAndOtherTeamsAreIgnored(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)

	gone := pull(9, "LBE-1", "x", "ccc", repo, 3, nil)
	gone["head"].(map[string]any)["repo"] = nil
	w.hub.pulls = []map[string]any{gone, pull(8, "Fixes LBE-1", "lbe-1", "bbb", "stranger/r", 2, nil)}
	w.hub.pushes = []map[string]any{pushed(4, "OUT-1", "ddd"), pushed(3, "utf-8", "ccc")}
	w.poll(t)

	want(t, w.triggers(t, id, true))
	if n := w.one(t, `SELECT count(*)::text FROM github_link`); n != "0" {
		t.Errorf("%s links, want none", n)
	}
}

func TestDraftsDoNotCountAsOpen(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)

	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 1, map[string]any{"draft": true})}
	w.poll(t)
	want(t, w.triggers(t, id, false))

	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 1, map[string]any{"updated_at": at(2)})}
	w.poll(t)
	want(t, w.triggers(t, id, false), "pull_opened")
}

func TestCIPassesOnlyWhenEveryRunHas(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.poll(t)

	one, two := ciRun(2, "aaa", "completed", "success", 5), ciRun(3, "aaa", "in_progress", "", 5)
	recent := time.Now().Add(-time.Minute)
	two["created_at"] = recent
	w.hub.runs = []map[string]any{two, one}
	if wait := w.poll(t); wait != busyEvery {
		t.Errorf("wait while CI runs = %s, want %s", wait, busyEvery)
	}
	want(t, w.triggers(t, id, false))

	two["status"], two["conclusion"], two["updated_at"] = "completed", "skipped", at(6)
	if wait := w.poll(t); wait != idleEvery {
		t.Errorf("wait after = %s, want %s", wait, idleEvery)
	}
	want(t, w.triggers(t, id, false), "ci_passed")
}

// Nothing new costs only conditional requests, and an outage loses nothing.
func TestQuietPollsAreCheapAndOutagesCatchUp(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)

	w.hub.requests, w.hub.fresh = 0, 0
	w.poll(t)
	if w.hub.requests != 4 || w.hub.fresh != 0 {
		t.Errorf("%d requests, %d of them not 304; want 4 and 0", w.hub.requests, w.hub.fresh)
	}

	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.hub.status = http.StatusBadGateway
	if wait := w.poller.Poll(context.Background()); wait != idleEvery {
		t.Errorf("wait = %s", wait)
	}
	want(t, w.triggers(t, id, true))

	w.hub.status = 0
	w.poll(t)
	want(t, w.triggers(t, id, false), "branch_pushed")
}

func TestAnUnknownAccountReadsNothing(t *testing.T) {
	w := newWorld(t)
	w.poller.email = "nobody@example.test"
	w.poller.Poll(context.Background())
	if w.hub.requests != 0 {
		t.Errorf("%d requests, want none", w.hub.requests)
	}
}

func TestApproval(t *testing.T) {
	r := func(id int64, who, state, association string) Review {
		out := Review{ID: id, State: state, Association: association, SubmittedAt: at(int(id))}
		out.User = &struct {
			Login string `json:"login"`
		}{who}
		return out
	}
	for name, c := range map[string]struct {
		reviews []Review
		want    int64
	}{
		"none":                      {nil, 0},
		"approved":                  {[]Review{r(1, "ann", "APPROVED", "OWNER")}, 1},
		"by a stranger":             {[]Review{r(1, "eve", "APPROVED", "NONE"), r(2, "eli", "APPROVED", "CONTRIBUTOR")}, 0},
		"a stranger cannot block":   {[]Review{r(1, "ann", "APPROVED", "MEMBER"), r(2, "eve", "CHANGES_REQUESTED", "NONE")}, 1},
		"a comment changes nothing": {[]Review{r(1, "ann", "APPROVED", "OWNER"), r(2, "ann", "COMMENTED", "OWNER")}, 1},
		"taken back":                {[]Review{r(1, "ann", "APPROVED", "OWNER"), r(2, "ann", "DISMISSED", "OWNER")}, 0},
		"someone wants changes":     {[]Review{r(1, "ann", "APPROVED", "OWNER"), r(2, "bob", "CHANGES_REQUESTED", "COLLABORATOR")}, 0},
		"then is satisfied": {[]Review{r(1, "bob", "CHANGES_REQUESTED", "COLLABORATOR"), r(2, "ann", "APPROVED", "OWNER"),
			r(3, "bob", "APPROVED", "COLLABORATOR")}, 3},
	} {
		if got, ok := approval(c.reviews); got.ID != c.want || ok != (c.want != 0) {
			t.Errorf("%s: %d, %v, want %d", name, got.ID, ok, c.want)
		}
	}
}

func TestAnApprovalIsNoticedOnce(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, nil)}
	w.poll(t)
	want(t, w.triggers(t, id, false), "pull_opened")

	w.hub.reviews = []map[string]any{review(1, "ann", "APPROVED", "OWNER")}
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, map[string]any{"updated_at": at(5)})}
	w.poll(t)
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, map[string]any{"updated_at": at(6)})}
	w.poll(t)
	want(t, w.triggers(t, id, false), "pull_opened", "pull_approved")
}

// The first read takes one page. A pull request merged long ago, below it, turns up when
// someone comments: linked, and not taken for a merge that just happened.
func TestAnOldPullRequestIsNotNews(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.exec(t, `UPDATE github_feed SET first_read_at = $1`, at(60))

	w.hub.reviews = []map[string]any{review(1, "ann", "APPROVED", "OWNER")}
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2,
		map[string]any{"state": "closed", "updated_at": at(90), "closed_at": at(9), "merged_at": at(9)})}
	w.poll(t)
	want(t, w.triggers(t, id, false))
	if got := w.one(t, `SELECT state FROM github_link WHERE kind = 'pull'`); got != "merged" {
		t.Errorf("link is %s, want merged", got)
	}

	// Open since before, it may have just been given its id.
	w.hub.reviews = nil
	w.hub.pulls = []map[string]any{pull(8, "LBE-1", "y", "bbb", repo, 3, map[string]any{"updated_at": at(91)})}
	w.poll(t)
	want(t, w.triggers(t, id, false), "pull_opened")
}
