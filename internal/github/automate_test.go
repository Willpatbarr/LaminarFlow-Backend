package github

import (
	"context"
	"errors"
	"testing"
	"time"
)

func (w *world) save(t *testing.T, mode string, rules ...Rule) Automation {
	t.Helper()
	cur, err := w.poller.store.Automation(context.Background(), w.me, w.team)
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.poller.store.Save(context.Background(), w.me, w.team, Automation{Mode: mode, Version: cur.Version, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func (w *world) at(t *testing.T, ticketID string) string {
	t.Helper()

	return w.one(t, `SELECT coalesce((SELECT name FROM status s WHERE s.id = t.status_id), 'none') FROM ticket t WHERE t.id = $1::uuid`, ticketID)
}

func (w *world) last(t *testing.T) LogEntry {
	t.Helper()
	log, err := w.poller.store.Log(context.Background(), w.me, w.team, 1)
	if err != nil || len(log) != 1 {
		t.Fatalf("log = %+v, %v", log, err)
	}

	return log[0]
}

func reason(e LogEntry) string {
	if e.Reason == nil {
		return ""
	}

	return *e.Reason
}

// A team that has saved nothing sees what the suggestions would do, and nothing moves.
func TestANewTeamIsInTestMode(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.poll(t)

	e := w.last(t)
	if e.Outcome != WouldMove || *e.From != "To Do" || *e.To != "In Progress" || *e.Identifier != "LBE-1" {
		t.Errorf("log = %+v", e)
	}
	if got := w.at(t, id); got != "To Do" || len(w.announced) != 0 {
		t.Errorf("ticket at %s, announced %v", got, w.announced)
	}
}

// Live, a ticket goes across the board with its work, and the history says what moved it.
func TestLiveRulesMoveTheTicket(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	a, _ := w.poller.store.Automation(context.Background(), w.me, w.team)
	for i := range a.Rules {
		a.Rules[i].ClosingOnly = a.Rules[i].Trigger == Landed
	}
	w.save(t, ModeLive, a.Rules...)

	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.poll(t)
	if got := w.at(t, id); got != "In Progress" {
		t.Fatalf("after the push: %s", got)
	}

	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "lbe-1", "aaa", repo, 2, nil)}
	w.poll(t)
	if got := w.at(t, id); got != "In Review" {
		t.Fatalf("after the pull request: %s", got)
	}

	w.hub.commits = []map[string]any{commit("ccc", "Half of it (LBE-1)", 0)}
	w.poll(t)
	if got, e := w.at(t, id), w.last(t); got != "In Review" || e.Outcome != NotMoved || reason(e) == "" {
		t.Fatalf("after a commit that finishes nothing: %s, %+v", got, e)
	}

	done := commit("ddd", "Fixes LBE-1", 1)
	w.hub.commits, w.hub.between = []map[string]any{done}, []map[string]any{done}
	w.poll(t)
	if got := w.at(t, id); got != "Done" {
		t.Fatalf("after the fix landed: %s", got)
	}

	want(t, w.announced, id, id, id)
	want(t, w.via, "GitHub", "GitHub", "GitHub")
}

// A poll that finds a whole pull request at once passes through it in order, and work
// committed before its branch was pushed still ends where landing puts it.
func TestCatchingUpEndsInTheRightPlace(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.save(t, ModeLive, Rule{Trigger: BranchPushed, From: FromAny, ToID: &w.doing, Enabled: true},
		Rule{Trigger: Landed, From: FromAny, ToID: &w.done, Enabled: true})

	w.hub.commits = []map[string]any{commit("ccc", "LBE-1", 0)}
	w.hub.pushes = []map[string]any{pushed(5, "lbe-1", "ccc")}
	w.poll(t)
	if got := w.at(t, id); got != "Done" {
		t.Errorf("ticket at %s, want Done", got)
	}
}

func TestOffDecidesNothing(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.save(t, ModeOff, Rule{Trigger: BranchPushed, From: FromAny, ToID: &w.done, Enabled: true})
	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.poll(t)
	if got, e := w.at(t, id), w.last(t); got != "To Do" || e.Outcome != NotMoved {
		t.Errorf("%s, %+v", got, e)
	}

	// Turned on later, what was passed over stays passed over.
	w.save(t, ModeLive, Rule{Trigger: BranchPushed, From: FromAny, ToID: &w.done, Enabled: true})
	w.poll(t)
	if got := w.at(t, id); got != "To Do" {
		t.Errorf("ticket at %s, want To Do", got)
	}
}

// Renaming a status changes nothing. Deleting one stops the rules that need it, and does
// not widen a rule that listed it.
func TestRulesSurviveStatusChanges(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	w.poll(t)
	w.save(t, ModeLive,
		Rule{Trigger: BranchPushed, From: FromListed, FromIDs: []string{w.review}, ToID: &w.done, Enabled: true},
		Rule{Trigger: PullRequestOpened, From: FromAny, ToID: &w.review, Enabled: true},
		Rule{Trigger: Landed, From: FromAny, ToID: &w.doing, Enabled: true})
	w.exec(t, `UPDATE status SET name = 'Doing' WHERE id = $1::uuid`, w.doing)
	w.exec(t, `DELETE FROM status WHERE id = $1::uuid`, w.review)

	a, err := w.poller.store.Automation(context.Background(), w.me, w.team)
	if err != nil || len(a.Rules) != 3 {
		t.Fatalf("%+v, %v", a, err)
	}
	if a.Rules[0].Problem() == "" || a.Rules[1].Problem() == "" || a.Rules[2].Problem() != "" {
		t.Errorf("problems = %q, %q, %q", a.Rules[0].Problem(), a.Rules[1].Problem(), a.Rules[2].Problem())
	}

	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.poll(t)
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "lbe-1", "aaa", repo, 2, nil)}
	w.poll(t)
	if got, e := w.at(t, id), w.last(t); got != "To Do" || e.Outcome != NotMoved {
		t.Errorf("%s, %+v", got, e)
	}
	w.hub.commits = []map[string]any{commit("ccc", "LBE-1", 0)}
	w.poll(t)
	if got := w.at(t, id); got != "Doing" {
		t.Errorf("ticket at %s, want Doing", got)
	}

	// The broken rules do not block another edit.
	w.save(t, ModeLive, a.Rules...)
}

func TestDecide(t *testing.T) {
	has := []status{{ID: "todo", Position: 1}, {ID: "doing", Position: 2}, {ID: "done", Position: 3}}
	p := func(s string) *string { return &s }
	rule := func(f func(*Rule)) Rule {
		r := Rule{Trigger: Landed, From: FromAny, ToID: p("doing"), Enabled: true}
		f(&r)
		return r
	}
	landed := Event{Trigger: Landed, Repo: "o/r"}

	for name, c := range map[string]struct {
		rules []Rule
		event Event
		at    *string
		to    string
	}{
		"any goes backwards":        {[]Rule{rule(func(r *Rule) {})}, landed, p("done"), "doing"},
		"earlier does not":          {[]Rule{rule(func(r *Rule) { r.From = FromEarlier })}, landed, p("done"), ""},
		"earlier from no status":    {[]Rule{rule(func(r *Rule) { r.From = FromEarlier })}, landed, nil, "doing"},
		"listed from no status":     {[]Rule{rule(func(r *Rule) { r.From, r.FromIDs = FromListed, []string{"todo"} })}, landed, nil, ""},
		"already there":             {[]Rule{rule(func(r *Rule) {})}, landed, p("doing"), ""},
		"disabled":                  {[]Rule{rule(func(r *Rule) { r.Enabled = false })}, landed, p("todo"), ""},
		"another repository":        {[]Rule{rule(func(r *Rule) { r.Repo = "o/other" })}, landed, p("todo"), ""},
		"this repository":           {[]Rule{rule(func(r *Rule) { r.Repo = "O/R" })}, landed, p("todo"), "doing"},
		"closing only, and not":     {[]Rule{rule(func(r *Rule) { r.ClosingOnly = true })}, landed, p("todo"), ""},
		"closing only, and it does": {[]Rule{rule(func(r *Rule) { r.ClosingOnly = true })}, Event{Trigger: Landed, Closing: true}, p("todo"), "doing"},
		"the first that fits": {[]Rule{rule(func(r *Rule) { r.ClosingOnly, r.ToID = true, p("done") }), rule(func(r *Rule) {}),
			rule(func(r *Rule) { r.ToID = p("done") })}, landed, p("todo"), "doing"},
	} {
		d := decide(c.rules, c.event, c.at, has)
		got := ""
		if d.To != nil {
			got = d.To.ID
		}
		if got != c.to || (got == "") != (d.Reason != "") {
			t.Errorf("%s: to %q (%s), want %q", name, got, d.Reason, c.to)
		}
	}
}

// Someone moves the ticket between the decision and the move: theirs stands, and the event
// is decided again from there. The hand's transaction is held open so that the poller reads
// the ticket as it was, then waits on the row.
func TestAMoveByHandWins(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	ctx := context.Background()
	w.poll(t)
	w.save(t, ModeLive, Rule{Trigger: BranchPushed, From: FromEarlier, ToID: &w.doing, Enabled: true})
	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}

	tx, err := w.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE ticket SET status_id = $2::uuid, version = version + 1 WHERE id = $1::uuid`, id, w.done); err != nil {
		t.Fatal(err)
	}

	polled := make(chan struct{})
	go func() { defer close(polled); w.poller.Poll(ctx) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if w.one(t, `SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) != "0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the poller never reached the move")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-polled

	if got := w.at(t, id); got != "Done" {
		t.Fatalf("ticket at %s, want Done", got)
	}
	if n := w.one(t, `SELECT count(*)::text FROM github_event WHERE handled_at IS NULL`); n != "1" {
		t.Errorf("%s events pending, want 1", n)
	}
	w.poll(t)
	if e := w.last(t); w.at(t, id) != "Done" || e.Outcome != NotMoved || *e.From != "Done" {
		t.Errorf("decided again: %s, %+v", w.at(t, id), e)
	}
}

func TestSaveChecksVersionReachAndRules(t *testing.T) {
	w := newWorld(t)
	ctx, store := context.Background(), w.poller.store
	good := Rule{Trigger: Landed, From: FromAny, ToID: &w.done, Enabled: true}
	w.save(t, ModeTest, good)

	if _, err := store.Save(ctx, w.me, w.team, Automation{Mode: ModeLive, Version: 0}); !errors.Is(err, ErrStale) {
		t.Errorf("stale save: %v", err)
	}

	other := w.one(t, `SELECT id::text FROM team WHERE name = 'Not mine'`)
	theirs := w.one(t, `INSERT INTO status (team_id, name, color, position, category) VALUES ($1::uuid, 'X', 'blue', 1, 'done') RETURNING id::text`, other)
	for name, err := range map[string]error{
		"read": func() error { _, err := store.Automation(ctx, w.me, other); return err }(),
		"save": func() error { _, err := store.Save(ctx, w.me, other, Automation{Mode: ModeOff}); return err }(),
		"log":  func() error { _, err := store.Log(ctx, w.me, other, 1); return err }(),
	} {
		if !errors.Is(err, ErrTeamNotFound) {
			t.Errorf("%s another team: %v", name, err)
		}
	}

	for field, bad := range map[string]Rule{
		"trigger":         {Trigger: "sneezed", From: FromAny, ToID: &w.done},
		"to_status_id":    {Trigger: Landed, From: FromAny, ToID: &theirs},
		"from_status_ids": {Trigger: Landed, From: FromListed, FromIDs: []string{theirs}, ToID: &w.done},
	} {
		_, err := store.Save(ctx, w.me, w.team, Automation{Mode: ModeLive, Version: 1, Rules: []Rule{good, bad}})
		var ir *InvalidRule
		if !errors.As(err, &ir) || ir.Field != field || ir.Index != 1 {
			t.Errorf("%s: %v", field, err)
		}
	}
	if a, err := store.Automation(ctx, w.me, w.team); err != nil || a.Mode != ModeTest || a.Version != 1 || len(a.Rules) != 1 {
		t.Errorf("after refusals: %+v, %v", a, err)
	}
}

// The suggested rules: whichever of approved, merged or landed comes first finishes it.
func TestSuggestedRulesFinishATicket(t *testing.T) {
	closed := map[string]any{"state": "closed", "updated_at": later(at(0), time.Now().Add(time.Hour)),
		"closed_at": time.Now().Add(time.Hour), "merged_at": time.Now().Add(time.Hour)}
	for name, happens := range map[string]func(*hub){
		"approved": func(h *hub) {
			h.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, nil)}
			h.reviews = []map[string]any{review(1, "ann", "APPROVED", "COLLABORATOR")}
		},
		"merged": func(h *hub) { h.pulls = []map[string]any{pull(7, "LBE-1", "x", "aaa", repo, 2, closed)} },
		"landed": func(h *hub) { h.commits = []map[string]any{commit("ccc", "Merge fix/LBE-1: one lock", 0)} },
	} {
		w := newWorld(t)
		id := w.ticket(t)
		w.poll(t)
		a, _ := w.poller.store.Automation(context.Background(), w.me, w.team)
		w.save(t, ModeLive, a.Rules...)
		happens(w.hub)
		w.poll(t)
		if got := w.at(t, id); got != "Done" {
			t.Errorf("%s: ticket at %s, want Done", name, got)
		}
	}
}

// A team with somewhere for approved work to wait gets it suggested.
func TestApprovedWorkWaitsWhereTheTeamSays(t *testing.T) {
	for _, r := range suggest([]status{{ID: "r", Name: "Code Review", Category: "in_progress", Position: 1},
		{ID: "m", Name: "Merge Ready", Category: "in_progress", Position: 2}, {ID: "d", Name: "Merged", Category: "done", Position: 3}}) {
		if r.Trigger == PullRequestApproved && *r.ToID != "m" || r.Trigger == PullRequestMerged && *r.ToID != "d" {
			t.Errorf("%s goes to %s", r.Trigger, *r.ToID)
		}
	}
}
