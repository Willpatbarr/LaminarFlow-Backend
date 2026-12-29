/*
╔═ poller.go ═══════════════════════════════════════════════════════════════════════════
║  github · reading every repository on a timer
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Poller       struct
║      NewPoller    func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      main  →  one goroutine, when GITHUB_TOKEN is set
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"
)

const (
	idleEvery = time.Minute

	// busyEvery applies while CI is running on a commit some ticket names.
	busyEvery = 20 * time.Second

	// busyFor stops a run that never finishes from keeping the poller busy.
	busyFor = 2 * time.Hour
)

/*
┏━ Poller ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  follows a list of repositories as one account
┣━ methods ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Run(ctx)     until ctx ends
┃      Poll(ctx)    once  →  how long to wait
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      NewPoller     one per process
*/

// Not safe for concurrent use: Run is the one caller, and polls never overlap.
type Poller struct {
	client   *Client
	store    *Service
	tickets  *ticket.Service
	accounts *account.Service
	announce Announcer
	repos    []string
	email    string

	// Kept in memory only. Losing them on a restart costs one full read of each feed.
	etags    map[string]string
	branches map[string]string

	// touched is the tickets whose links or CI changed in this poll.
	touched map[string]bool

	// said is the last problem logged about each thing, so one that lasts is logged once.
	said map[string]string
}

// NewPoller returns a Poller over repos ("owner/name") that acts as the account with email.
// announce may be nil, which tells nobody.
func NewPoller(client *Client, store *Service, tickets *ticket.Service, accounts *account.Service, announce Announcer, repos []string, email string) *Poller {
	return &Poller{client: client, store: store, tickets: tickets, accounts: accounts, announce: announce, repos: repos, email: email,
		etags: map[string]string{}, branches: map[string]string{}, touched: map[string]bool{}, said: map[string]string{}}
}

// Run polls until ctx ends.
func (p *Poller) Run(ctx context.Context) {
	for {
		timer := time.NewTimer(p.Poll(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Poll reads every repository once and says how long to wait before the next time. One
// repository failing does not stop the others, and what failed is read again next time.
func (p *Poller) Poll(ctx context.Context) time.Duration {
	me, err := p.accounts.IDByEmail(ctx, p.email)
	p.note(ctx, "GITHUB_ACCOUNT", err)
	if err != nil {
		return idleEvery
	}

	var limited *RateLimited
	for _, repo := range p.repos {
		err := p.repo(ctx, me, repo)
		p.note(ctx, repo, err)
		if errors.As(err, &limited) {
			break
		}
	}

	// Whatever was read is acted on, even when something else could not be.
	p.note(ctx, "rules", p.automate(ctx, me))
	p.note(ctx, "announce", p.refresh(ctx, me))
	if limited != nil {
		return max(time.Until(limited.Until), idleEvery)
	}

	busy, err := p.store.running(ctx, time.Now().Add(-busyFor))
	p.note(ctx, "running", err)
	if busy {
		return busyEvery
	}

	return idleEvery
}

// refresh tells clients whose tickets have news on GitHub, once each per poll.
func (p *Poller) refresh(ctx context.Context, me string) error {
	ids := slices.Sorted(maps.Keys(p.touched))
	clear(p.touched)
	if p.announce == nil {
		return nil
	}
	for _, id := range ids {
		t, err := p.tickets.Get(ctx, me, id)
		if errors.Is(err, ticket.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		p.announce.GitHubUpdated(ctx, me, t)
	}

	return nil
}

// note logs a problem when it starts, changes or clears, not once a minute while it lasts.
func (p *Poller) note(ctx context.Context, about string, err error) {
	if ctx.Err() != nil {
		return
	}

	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg == p.said[about] {
		return
	}
	p.said[about] = msg

	if msg == "" {
		log.Printf("github: %s: working again", about)
		return
	}
	log.Printf("github: %s: %s", about, msg)
}

// repo reads the four feeds. Runs are last, so a run finds the links the others just made.
func (p *Poller) repo(ctx context.Context, me, repo string) error {
	if p.branches[repo] == "" {
		b, err := p.client.DefaultBranch(ctx, repo)
		if err != nil {
			return err
		}
		p.branches[repo] = b
	}

	for _, feed := range []func(context.Context, string, string) error{p.pushes, p.pulls, p.commits, p.runs} {
		if err := feed(ctx, me, repo); err != nil {
			return err
		}
	}

	return nil
}

// follow is what the four feeds share: read from the cursor, hand each item over oldest
// first, then remember where it got to.
//
// first is true on the first read ever, which takes one page and announces nothing.
// next names the cursor for what was read; it is given nothing when the feed is empty.
func follow[T any](ctx context.Context, p *Poller, repo, feed string,
	fetch func(ctx context.Context, repo, etag string, seen func(T) bool) (Page[T], error),
	seen func(cursor string, it T) bool,
	next func(cursor string, items []T) string,
	each func(first bool, items []T) error,
) error {
	cursor, read, err := p.store.cursor(ctx, repo, feed)
	if err != nil {
		return err
	}

	slot := repo + " " + feed
	page, err := fetch(ctx, repo, p.etags[slot], func(it T) bool { return !read || seen(cursor, it) })
	if err != nil {
		return err
	}
	if page.Unchanged {
		return nil
	}
	if page.Truncated {
		log.Printf("github: %s: more %s activity than one read goes back; the oldest was skipped", repo, feed)
	}

	slices.Reverse(page.Items)
	if err := each(!read, page.Items); err != nil {
		return err
	}
	if err := p.store.setCursor(ctx, repo, feed, next(cursor, page.Items)); err != nil {
		return err
	}
	// Last: with an ETag saved for a page that was not stored, the next read would be told
	// nothing changed.
	p.etags[slot] = page.ETag

	return nil
}

func (p *Poller) pushes(ctx context.Context, me, repo string) error {
	at := func(cursor string) int64 {
		n, _ := strconv.ParseInt(cursor, 10, 64)
		return n
	}

	return follow(ctx, p, repo, feedPush, p.client.Pushes,
		func(cursor string, it Push) bool { return it.ID <= at(cursor) },
		func(cursor string, items []Push) string {
			newest := at(cursor)
			for _, it := range items {
				newest = max(newest, it.ID)
			}
			return strconv.FormatInt(newest, 10)
		},
		func(first bool, items []Push) error {
			for _, it := range items {
				branch, ok := strings.CutPrefix(it.Ref, "refs/heads/")
				if !ok || branch == p.branches[repo] || strings.Trim(it.After, "0") == "" {
					continue
				}
				link := Link{Repo: repo, Kind: KindBranch, Ref: branch, Title: branch,
					URL:     "https://github.com/" + repo + "/tree/" + (&url.URL{Path: branch}).EscapedPath(),
					HeadSHA: it.After, OccurredAt: it.Timestamp}
				// Once per branch, not per push: a ticket someone moved back by hand stays.
				if err := p.record(ctx, me, first, named("", branch), link,
					occurrence{BranchPushed, "push:" + repo + ":" + branch, it.Timestamp}); err != nil {
					return err
				}
			}
			return nil
		})
}

func (p *Poller) pulls(ctx context.Context, me, repo string) error {
	since, _, err := p.store.since(ctx, repo, feedPull)
	if err != nil {
		return err
	}

	return follow(ctx, p, repo, feedPull, p.client.Pulls,
		func(cursor string, it Pull) bool { return it.UpdatedAt.Before(moment(cursor)) },
		func(cursor string, items []Pull) string {
			newest := moment(cursor)
			for _, it := range items {
				newest = later(newest, it.UpdatedAt)
			}
			return newest.Format(time.RFC3339Nano)
		},
		func(first bool, items []Pull) error {
			for _, it := range items {
				// From a fork: anyone can open one on a public repository, naming any ticket.
				if it.Head.Repo == nil || !strings.EqualFold(it.Head.Repo.FullName, repo) {
					continue
				}

				names := named(it.Body, it.Title, it.Head.Ref)
				key := "pull:" + repo + ":" + strconv.Itoa(it.Number)
				state, happened := PullDraft, []occurrence(nil)
				if !it.Draft || it.MergedAt != nil {
					state = PullOpen
					happened = append(happened, occurrence{PullRequestOpened, key + ":opened", it.CreatedAt})
				}
				// Reviews cost a request for each pull request, so only for one that names something
				// and is not old news. On the first read everything is.
				if len(names) > 0 && !first && (it.State == "open" || it.MergedAt != nil && !it.MergedAt.Before(since)) {
					reviews, err := p.client.Reviews(ctx, repo, it.Number)
					if err != nil {
						return err
					}
					if r, ok := approval(reviews); ok {
						happened = append(happened, occurrence{PullRequestApproved, key + ":approved:" + strconv.FormatInt(r.ID, 10), r.SubmittedAt})
					}
				}
				switch {
				case it.MergedAt != nil:
					state = PullMerged
					happened = append(happened, occurrence{PullRequestMerged, key + ":merged", *it.MergedAt})
				case it.State == "closed" && it.ClosedAt != nil:
					state = PullClosed
					happened = append(happened, occurrence{PullRequestClosed, key + ":closed:" + it.ClosedAt.UTC().Format(time.RFC3339), *it.ClosedAt})
				}

				// What happened before the repository was followed is not news, however late the pull
				// request turns up. An open one that opened back then is: it may have just left draft,
				// or been given its id.
				var old, news []occurrence
				for _, h := range happened {
					if h.at.Before(since) && (h.trigger != PullRequestOpened || it.State != "open") {
						old = append(old, h)
					} else {
						news = append(news, h)
					}
				}

				link := Link{Repo: repo, Kind: KindPull, Ref: strconv.Itoa(it.Number), Title: it.Title,
					URL: it.URL, State: &state, HeadSHA: it.Head.SHA, OccurredAt: it.UpdatedAt}
				if err := p.record(ctx, me, first, names, link, news...); err != nil {
					return err
				}
				if err := p.record(ctx, me, true, names, link, old...); err != nil {
					return err
				}
			}
			return nil
		})
}

// approval is the newest approval of a pull request that is approved: at least one stands and
// no request for changes does. Each person's last word counts, and only from people with
// access: on a public repository anyone at all can press Approve.
func approval(reviews []Review) (Review, bool) {
	last := map[string]Review{}
	for _, r := range reviews {
		if r.User == nil || !slices.Contains([]string{"OWNER", "MEMBER", "COLLABORATOR"}, r.Association) {
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			last[r.User.Login] = r
		}
	}

	var newest Review
	for _, r := range last {
		if r.State == "CHANGES_REQUESTED" {
			return Review{}, false
		}
		if r.State == "APPROVED" && r.SubmittedAt.After(newest.SubmittedAt) {
			newest = r
		}
	}

	return newest, newest.ID != 0
}

// commits watches the default branch's newest commit, and asks GitHub what arrived between
// it and the last one seen. Reading down the list would not do: it is in date order, so a
// branch of older commits merged today sits below commits already read.
func (p *Poller) commits(ctx context.Context, me, repo string) error {
	rewritten := false

	return follow(ctx, p, repo, feedCommit,
		func(ctx context.Context, repo, etag string, _ func(Commit) bool) (Page[Commit], error) {
			cursor, _, err := p.store.cursor(ctx, repo, feedCommit)
			if err != nil {
				return Page[Commit]{}, err
			}
			page, err := p.client.Commits(ctx, repo, etag, func(Commit) bool { return true })
			if err != nil || page.Unchanged || len(page.Items) == 0 || cursor == "" || page.Items[0].SHA == cursor {
				return page, err
			}

			between, err := p.client.Between(ctx, repo, cursor, page.Items[0].SHA)
			if errors.Is(err, ErrGone) {
				// The branch was rewritten and the cursor is no longer in the repository. Link
				// the newest page, but announce nothing: old work under new shas is not news.
				rewritten = true
				return page, nil
			}
			between.ETag = page.ETag
			if between.Truncated {
				// Oldest first, so what is left is the newest. No ETag, and the next poll goes on
				// from where this one stopped.
				between.ETag, between.Truncated = "", false
			}

			return between, err
		},
		func(string, Commit) bool { return true },
		func(cursor string, items []Commit) string {
			if len(items) == 0 {
				return cursor
			}
			return items[len(items)-1].SHA
		},
		func(first bool, items []Commit) error {
			for _, it := range items {
				subject := firstLine(it.Commit.Message)
				link := Link{Repo: repo, Kind: KindCommit, Ref: it.SHA, Title: subject,
					URL: it.URL, HeadSHA: it.SHA, OccurredAt: it.Commit.Committer.Date}
				// Landing is now, not when the commit was written: that is usually before its own
				// branch was pushed, and events are acted on in order.
				if err := p.record(ctx, me, first || rewritten, named(it.Commit.Message, subject), link,
					occurrence{Landed, "commit:" + repo + ":" + it.SHA, time.Now()}); err != nil {
					return err
				}
			}
			return nil
		})
}

func (p *Poller) runs(ctx context.Context, me, repo string) error {
	return follow(ctx, p, repo, feedRun, p.client.Runs,
		func(cursor string, it Run) bool { return it.CreatedAt.Before(moment(cursor)) },
		func(cursor string, items []Run) string {
			newest := moment(cursor)
			for _, it := range items {
				newest = later(newest, it.CreatedAt)
			}
			return newest.Format(time.RFC3339Nano)
		},
		func(first bool, items []Run) error {
			var changed []string
			for _, it := range items {
				ok, err := p.store.saveRun(ctx, repo, it)
				if err != nil {
					return err
				}
				if ok && !slices.Contains(changed, it.HeadSHA) {
					changed = append(changed, it.HeadSHA)
				}
			}
			for _, sha := range changed {
				if err := p.judge(ctx, repo, sha, first); err != nil {
					return err
				}
			}
			return nil
		})
}

// judge records what CI said about a commit, for every ticket whose link points at it.
func (p *Poller) judge(ctx context.Context, repo, sha string, first bool) error {
	runs, err := p.store.runsOf(ctx, repo, sha)
	if err != nil {
		return err
	}

	var happened []Event
	key := make([]string, 0, len(runs))
	last := Run{}
	for _, r := range runs {
		one := fmt.Sprintf("%d.%d", r.ID, r.Attempt)
		key = append(key, one)
		if r.UpdatedAt.After(last.UpdatedAt) {
			last = r
		}
		if r.Status == "completed" && Failed(r.Conclusion) {
			happened = append(happened, Event{Trigger: CIFailed, Key: "ci:" + repo + ":" + one + ":failed",
				URL: r.URL, OccurredAt: r.UpdatedAt})
		}
	}
	if CIState(runs) == CIIsPassing {
		happened = append(happened, Event{Trigger: CIPassed, Key: "ci:" + repo + ":" + strings.Join(key, ",") + ":passed",
			URL: last.URL, OccurredAt: last.UpdatedAt})
	}

	tickets, err := p.store.ticketsAt(ctx, repo, sha)
	if err != nil {
		return err
	}
	for _, id := range tickets {
		if !first {
			p.touched[id] = true
		}
		for _, e := range happened {
			e.TicketID, e.Repo = id, repo
			if err := p.store.addEvent(ctx, e, first); err != nil {
				return err
			}
		}
	}

	return nil
}

// Failed reports whether a finished run's conclusion means something is wrong. A cancelled
// run says nothing either way: a newer push usually cancelled it.
func Failed(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "startup_failure", "action_required":
		return true
	}

	return false
}

type occurrence struct {
	trigger Trigger
	key     string
	at      time.Time
}

// record links the tickets named to link, and adds what happened to each. An id that is no
// ticket this account can see is skipped: most are not ticket ids at all.
func (p *Poller) record(ctx context.Context, me string, first bool, named map[string]bool, link Link, happened ...occurrence) error {
	for identifier, closing := range named {
		t, err := p.tickets.ByIdentifier(ctx, me, identifier)
		if errors.Is(err, ticket.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}

		link.TicketID = t.ID
		changed, err := p.store.saveLink(ctx, link)
		if err != nil {
			return err
		}
		if changed && !first {
			p.touched[t.ID] = true
		}
		for _, h := range happened {
			if err := p.store.addEvent(ctx, Event{TicketID: t.ID, Key: h.key, Trigger: h.trigger, Repo: link.Repo,
				Closing: closing, URL: link.URL, OccurredAt: h.at}, first); err != nil {
				return err
			}
		}
	}

	return nil
}

func moment(cursor string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, cursor)

	return t.UTC()
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b.UTC()
	}

	return a
}
