/*
╔═ trigger.go ══════════════════════════════════════════════════════════════════════════
║  github · the things that can happen
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Trigger     string
║      Triggers    the list of them
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

// Trigger is a kind of occurrence. This list is the one place they are defined: a new one
// is a constant, a row in Triggers, and the line in the poller that notices it.
type Trigger string

const (
	BranchPushed        Trigger = "branch_pushed"
	PullRequestOpened   Trigger = "pull_opened"
	PullRequestApproved Trigger = "pull_approved"
	PullRequestMerged   Trigger = "pull_merged"
	PullRequestClosed   Trigger = "pull_closed"
	Landed              Trigger = "landed"
	CIFailed            Trigger = "ci_failed"
	CIPassed            Trigger = "ci_passed"
)

// Triggers is every trigger, with what it means.
var Triggers = []struct {
	Name Trigger
	Doc  string
}{
	{BranchPushed, "The first push of a branch whose name has the ticket's id."},
	{PullRequestOpened, "A pull request naming the ticket opened, or left draft."},
	{PullRequestApproved, "A pull request naming the ticket was approved by someone with access to the repository, and nobody else's request for changes stands."},
	{PullRequestMerged, "A pull request naming the ticket merged."},
	{PullRequestClosed, "A pull request naming the ticket closed without merging."},
	{Landed, "A commit naming the ticket reached the default branch, by a merge or a direct push."},
	{CIFailed, "A CI run failed on the newest commit of the ticket's branch or pull request, or on a commit naming it."},
	{CIPassed, "Every CI run on such a commit finished, and none failed."},
}
