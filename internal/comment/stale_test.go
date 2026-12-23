package comment

import "testing"

func TestChangedRunes(t *testing.T) {
	for _, c := range []struct {
		before, after string
		want          int
	}{
		{"same", "same", 0},
		{"", "", 0},
		{"hello", "hallo", 1},
		{"hello world", "hello brave world", 6},
		{"abc", "", 3},
		{"", "abc", 3},
		{"aaaa", "aaa", 1},
		{"héllo 🎉 x", "héllo 🎊 x", 1}, // runes, not bytes
	} {
		if got := ChangedRunes(c.before, c.after); got != c.want {
			t.Errorf("ChangedRunes(%q, %q) = %d, want %d", c.before, c.after, got, c.want)
		}
	}
}

func TestIsStaleIsTheTenPercentRuleAlone(t *testing.T) {
	long := "Columns assume one status each, and a board shows them."
	if isStale(long, "Columns assume one status eac, and a board shows them.", 10) {
		t.Error("a typo made the approval stale")
	}
	if !isStale(long, "Every column is fed by a label now, and a board shows them.", 10) {
		t.Error("a rewritten sentence kept the approval")
	}
	// No small-text exception: 1 of 5 is 20%.
	if !isStale("hello", "hallo", 10) {
		t.Error("1 of 5 is over 10%")
	}
	// Exactly on the threshold is not over it.
	if isStale("0123456789", "012345678x", 10) {
		t.Error("1 of 10 is exactly 10%, not more than")
	}
	if isStale("", "", 10) {
		t.Error("an empty range changed")
	}
}

func TestSliceClampsToTheText(t *testing.T) {
	if got := slice("héllo", 1, 3); got != "él" {
		t.Errorf("slice = %q", got)
	}
	if got := slice("abc", 2, 9); got != "c" {
		t.Errorf("past the end = %q", got)
	}
	if got := slice("abc", 5, 9); got != "" {
		t.Errorf("wholly past the end = %q", got)
	}
}

func TestTrackMovesARangeWithItsWords(t *testing.T) {
	const doc = "First line here.\n\nApproved words stay."
	for _, c := range []struct {
		name, after        string
		start, end         int
		wantStart, wantEnd int
	}{
		{"same text", doc, 18, 32, 18, 32},
		{"typed above", "Hello. " + doc, 18, 32, 25, 39},
		{"typed right before", "First line here.\n\nXApproved words stay.", 18, 32, 19, 33},
		{"typed right after", "First line here.\n\nApproved wordsX stay.", 18, 32, 18, 32},
		{"deleted above", "Approved words stay.", 18, 32, 0, 14},
		{"typed below", doc + " More.", 18, 32, 18, 32},
		{"edited inside", "First line here.\n\nApproved wurds stay.", 18, 32, 18, 32},
		{"edited above and below at once", "Hi. First line here.\n\nApproved words stay. More.", 18, 32, 22, 36},
		{"words gone", "First line here.\n\nSomething else.", 18, 32, 18, 32},
		{"caret above an insert", "Hello. " + doc, 18, 18, 25, 25},
		{"emoji above counts as one", "🎉" + doc, 18, 32, 19, 33},
	} {
		s, e := track(doc, c.after, c.start, c.end)
		if s != c.wantStart || e != c.wantEnd {
			t.Errorf("%s: track = %d..%d, want %d..%d", c.name, s, e, c.wantStart, c.wantEnd)
		}
	}
}
