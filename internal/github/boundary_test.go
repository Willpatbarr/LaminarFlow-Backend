package github

import (
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/sqlguard"
)

// A link or an event is only right if it was matched the way this package matches, and an
// event only counts once if every insert goes through its unique key.
func TestNoGitHubSQLOutsideThisPackage(t *testing.T) {
	sqlguard.Assert(t, sqlguard.Rule{
		Owner: "github",
		Tables: []string{"github_feed", "github_link", "github_run", "github_event",
			"github_automation", "github_rule", "github_rule_from"},
		Fixtures: []string{"api"},
	})
}
