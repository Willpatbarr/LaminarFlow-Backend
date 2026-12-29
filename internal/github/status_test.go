package github

import (
	"context"
	"errors"
	"testing"
)

func TestCIState(t *testing.T) {
	r := func(status, conclusion string) Run { return Run{Status: status, Conclusion: conclusion} }
	ok, bad, busy, off := r("completed", "success"), r("completed", "failure"), r("in_progress", ""), r("completed", "cancelled")

	for want, sets := range map[string][][]Run{
		CINone:      {nil},
		CIIsPassing: {{ok}, {ok, r("completed", "skipped")}},
		CIRunning:   {{busy}, {ok, busy}, {off, busy}, {r("queued", "")}},
		CIIsFailing: {{bad}, {ok, bad}, {bad, busy}, {off, bad}},
		CICancelled: {{off}, {ok, off}},
	} {
		for _, runs := range sets {
			if got := CIState(runs); got != want {
				t.Errorf("%+v = %s, want %s", runs, got, want)
			}
		}
	}
}

func TestTicketStatus(t *testing.T) {
	w := newWorld(t)
	id := w.ticket(t)
	ctx, store := context.Background(), w.poller.store
	read := func() TicketStatus {
		t.Helper()
		s, err := store.TicketStatus(ctx, w.me, id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	w.poll(t)
	if s := read(); s.CI != CINone || len(s.Links) != 0 {
		t.Errorf("before anything: %+v", s)
	}

	w.hub.pushes = []map[string]any{pushed(1, "lbe-1", "aaa")}
	w.hub.pulls = []map[string]any{pull(7, "LBE-1", "lbe-1", "aaa", repo, 2, nil)}
	w.hub.runs = []map[string]any{ciRun(3, "aaa", "in_progress", "", 3)}
	w.poll(t)
	s := read()
	if s.CI != CIRunning || len(s.Links) != 2 || s.Links[0].Kind != KindPull || *s.Links[0].State != PullOpen ||
		len(s.Links[0].Runs) != 1 || s.Links[1].CI != CIRunning {
		t.Errorf("while CI runs: %+v", s)
	}
	// Once for the poll, however many links and runs changed in it.
	want(t, w.refreshed, id)

	w.poll(t)
	want(t, w.refreshed, id)

	w.hub.runs = []map[string]any{ciRun(3, "aaa", "completed", "failure", 5)}
	w.poll(t)
	if s := read(); s.CI != CIIsFailing {
		t.Errorf("after it failed: %+v", s)
	}
	want(t, w.refreshed, id, id)

	hidden := w.one(t, `SELECT t.id::text FROM ticket t WHERE t.title = 'Hidden'`)
	if _, err := store.TicketStatus(ctx, w.me, hidden); !errors.Is(err, ErrTicketNotFound) {
		t.Errorf("another team's ticket: %v", err)
	}
}
