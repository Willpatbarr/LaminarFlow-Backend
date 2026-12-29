package github

import (
	"maps"
	"slices"
	"testing"
)

func TestMentions(t *testing.T) {
	for text, want := range map[string][]string{
		"fix/LBE-84":                      {"LBE-84"},
		"lbe-84-lock-backups":             {"LBE-84"},
		"LAM-100-B":                       {"LAM-100"},
		"Revive a view (LFW-128, lfs-77)": {"LFW-128", "LFS-77"},
		"LBE-84 and LBE-84 again":         {"LBE-84"},
		"lfw2/id-letters":                 nil,
		"AB-1 TOOLONG-2 XLBE84":           nil,
		"LBE-12345678901":                 nil,
	} {
		if got := mentions(text); !slices.Equal(got, want) {
			t.Errorf("mentions(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestCloses(t *testing.T) {
	for text, want := range map[string][]string{
		"Fixes LBE-84":                       {"LBE-84"},
		"closes: LBE-84, lbe-85 and LBE-86.": {"LBE-84", "LBE-85", "LBE-86"},
		"Resolved LBE-1 & LBE-2":             {"LBE-1", "LBE-2"},
		"Fixes LBE-1. See LBE-2":             {"LBE-1"},
		"Merge fix/LBE-84: one lock":         nil,
		"prefixes LBE-84":                    nil,
		"LBE-84 fixes the lock":              nil,
	} {
		if got := slices.Sorted(maps.Keys(closes(text))); !slices.Equal(got, want) {
			t.Errorf("closes(%q) = %q, want %q", text, got, want)
		}
	}
}

// The body counts only where it closes something.
func TestNamed(t *testing.T) {
	got := named("As LBE-75 did.\n\nFixes LBE-85", "One lock (LBE-84)")
	if want := map[string]bool{"LBE-84": false, "LBE-85": true}; !maps.Equal(got, want) {
		t.Errorf("named = %v, want %v", got, want)
	}
}
