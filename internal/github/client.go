/*
╔═ client.go ═══════════════════════════════════════════════════════════════════════════
║  github · reading GitHub's REST API
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Client          struct
║      Push · Pull · Commit · Run
║      Page            struct
║      RateLimited     error
║      ErrGone         error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      the poller  →  one call per feed, per repository, per poll
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

// Package github follows GitHub repositories by polling: which branches, pull requests and
// commits name a ticket, and how CI went on them. Why polling: docs/adr/0010-github-polling.md.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is GitHub's API.
const DefaultBaseURL = "https://api.github.com"

const (
	requestTimeout = 20 * time.Second

	// maxBody bounds one response. A page of fifty runs is about a megabyte.
	maxBody = 16 << 20

	perPage = 50

	// maxPages bounds how far back one read goes to catch up after downtime.
	maxPages = 10

	// defaultPause is how long to wait when GitHub says to slow down but not for how long.
	defaultPause = time.Minute
)

// RateLimited means GitHub asked for no more requests before Until.
type RateLimited struct {
	Until time.Time
}

func (e *RateLimited) Error() string {
	return "github: rate limited until " + e.Until.UTC().Format(time.RFC3339)
}

// ErrGone is a 404: not there, or not this token's to see. GitHub does not say which.
var ErrGone = errors.New("404 Not Found (missing, or the token has no access)")

// Push is one change to a branch, from the repository's activity feed. After is all zeros
// when the branch was deleted.
type Push struct {
	ID        int64     `json:"id"`
	Ref       string    `json:"ref"`
	After     string    `json:"after"`
	Type      string    `json:"activity_type"`
	Timestamp time.Time `json:"timestamp"`
}

// Pull is one pull request.
type Pull struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Draft     bool       `json:"draft"`
	URL       string     `json:"html_url"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// Review is one review of a pull request.
type Review struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"` // APPROVED, CHANGES_REQUESTED, DISMISSED, COMMENTED, PENDING
	SubmittedAt time.Time `json:"submitted_at"`
	Association string    `json:"author_association"`
	User        *struct {
		Login string `json:"login"`
	} `json:"user"`
}

// Commit is one commit on the default branch.
type Commit struct {
	SHA    string `json:"sha"`
	URL    string `json:"html_url"`
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// Run is one GitHub Actions workflow run. Conclusion is empty until Status is "completed".
type Run struct {
	ID         int64     `json:"id"`
	Attempt    int       `json:"run_attempt"`
	Workflow   string    `json:"name"`
	HeadSHA    string    `json:"head_sha"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	URL        string    `json:"html_url"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Page is what one read of a feed returned, newest first.
type Page[T any] struct {
	Items []T

	// ETag goes back on the next read, which then costs nothing if nothing changed.
	ETag string

	// Unchanged: GitHub answered 304. Items is empty.
	Unchanged bool

	// Truncated: maxPages were read without reaching anything already seen.
	Truncated bool
}

/*
┏━ Client ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  read-only access to GitHub with one token
┣━ methods ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      DefaultBranch(ctx, repo)             →  string, error
┃      Pushes(ctx, repo, etag, seen)        →  Page[Push], error
┃      Pulls(ctx, repo, etag, seen)         →  Page[Pull], error
┃      Reviews(ctx, repo, number)           →  []Review, error
┃      Commits(ctx, repo, etag, seen)       →  Page[Commit], error
┃      Between(ctx, repo, base, head)       →  Page[Commit], error
┃      Runs(ctx, repo, etag, seen)          →  Page[Run], error
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      NewClient                             one per process
*/

// repo is always "owner/name". seen says an item was read before; a read goes on to older
// pages until it meets one, so nothing is missed after downtime.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// NewClient returns a Client. base is DefaultBaseURL outside tests.
func NewClient(base, token string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: requestTimeout}}
}

// DefaultBranch is the branch work lands on.
func (c *Client) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := c.get(ctx, c.base+"/repos/"+repo, "", &out); err != nil {
		return "", err
	}
	if out.DefaultBranch == "" {
		return "", fmt.Errorf("github: %s has no default branch", repo)
	}

	return out.DefaultBranch, nil
}

// Pushes reads branch activity.
func (c *Client) Pushes(ctx context.Context, repo, etag string, seen func(Push) bool) (Page[Push], error) {
	return read(ctx, c, "/repos/"+repo+"/activity", nil, etag, seen, plain[Push])
}

// Pulls reads pull requests in any state, most recently updated first.
func (c *Client) Pulls(ctx context.Context, repo, etag string, seen func(Pull) bool) (Page[Pull], error) {
	return read(ctx, c, "/repos/"+repo+"/pulls",
		url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}}, etag, seen, plain[Pull])
}

// Reviews reads a pull request's reviews, oldest first.
func (c *Client) Reviews(ctx context.Context, repo string, number int) ([]Review, error) {
	page, err := read(ctx, c, "/repos/"+repo+"/pulls/"+strconv.Itoa(number)+"/reviews", nil, "",
		func(Review) bool { return false }, plain[Review])

	return page.Items, err
}

// Commits reads the default branch.
func (c *Client) Commits(ctx context.Context, repo, etag string, seen func(Commit) bool) (Page[Commit], error) {
	return read(ctx, c, "/repos/"+repo+"/commits", nil, etag, seen, plain[Commit])
}

// Between is what head has that base has not, newest first like the feeds. ErrGone when
// either is no longer in the repository.
func (c *Client) Between(ctx context.Context, repo, base, head string) (Page[Commit], error) {
	page, err := read(ctx, c, "/repos/"+repo+"/compare/"+base+"..."+head, nil, "", func(Commit) bool { return false },
		func(raw json.RawMessage) ([]Commit, error) {
			var out struct {
				Commits []Commit `json:"commits"`
			}
			err := json.Unmarshal(raw, &out)

			return out.Commits, err
		})
	slices.Reverse(page.Items) // GitHub gives this one oldest first

	return page, err
}

// Runs reads workflow runs, most recently started first.
func (c *Client) Runs(ctx context.Context, repo, etag string, seen func(Run) bool) (Page[Run], error) {
	return read(ctx, c, "/repos/"+repo+"/actions/runs", nil, etag, seen, func(raw json.RawMessage) ([]Run, error) {
		var out struct {
			Runs []Run `json:"workflow_runs"`
		}
		err := json.Unmarshal(raw, &out)

		return out.Runs, err
	})
}

func plain[T any](raw json.RawMessage) ([]T, error) {
	var out []T
	err := json.Unmarshal(raw, &out)

	return out, err
}

func read[T any](ctx context.Context, c *Client, path string, q url.Values, etag string,
	seen func(T) bool, decode func(json.RawMessage) ([]T, error)) (Page[T], error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", strconv.Itoa(perPage))

	var out Page[T]
	next := c.base + path + "?" + q.Encode()
	for page := 1; next != ""; page++ {
		if page > maxPages {
			out.Truncated = true
			break
		}

		var raw json.RawMessage
		res, err := c.get(ctx, next, etag, &raw)
		if err != nil {
			return Page[T]{}, err
		}
		if res.unchanged {
			return Page[T]{ETag: etag, Unchanged: true}, nil
		}
		if page == 1 {
			out.ETag = res.etag
		}
		etag = "" // only the first page is conditional

		items, err := decode(raw)
		if err != nil {
			return Page[T]{}, fmt.Errorf("github: decode %s: %w", path, err)
		}
		out.Items = append(out.Items, items...)

		next = res.next
		for _, it := range items {
			if seen(it) {
				next = ""
				break
			}
		}
	}

	return out, nil
}

type result struct {
	etag      string
	next      string
	unchanged bool
}

func (c *Client) get(ctx context.Context, target, etag string, into any) (result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return result{}, fmt.Errorf("github: request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "laminarflow")
	req.Header.Set("Authorization", "Bearer "+c.token)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return result{}, fmt.Errorf("github: %w", err)
	}
	defer resp.Body.Close()

	path := req.URL.Path
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return result{unchanged: true}, nil

	case limited(resp):
		return result{}, &RateLimited{Until: retryAt(resp.Header, time.Now())}

	case resp.StatusCode == http.StatusNotFound:
		return result{}, fmt.Errorf("github: GET %s: %w", path, ErrGone)

	case resp.StatusCode != http.StatusOK:
		// The status and path only: a body can echo things that do not belong in a log.
		return result{}, fmt.Errorf("github: GET %s: %s", path, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return result{}, fmt.Errorf("github: read %s: %w", path, err)
	}
	if len(body) > maxBody {
		return result{}, fmt.Errorf("github: GET %s: response over %d bytes", path, maxBody)
	}
	if err := json.Unmarshal(body, into); err != nil {
		return result{}, fmt.Errorf("github: decode %s: %w", path, err)
	}

	next, err := c.nextPage(resp.Header.Get("Link"))
	if err != nil {
		return result{}, err
	}

	return result{etag: resp.Header.Get("ETag"), next: next}, nil
}

// limited: 429, or a 403 that carries a rate limit rather than a refusal.
func limited(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}

	return resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")
}

func retryAt(h http.Header, now time.Time) time.Time {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return now.Add(time.Duration(s) * time.Second)
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if unix, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if at := time.Unix(unix, 0); at.After(now) {
				return at
			}
		}
	}

	return now.Add(defaultPause)
}

var errForeignPage = errors.New("github: the next page is on another host")

// nextPage reads rel="next" from a Link header. The address comes from a response and the
// request to it carries the token, so it must be on the host the token was given for.
func (c *Client) nextPage(link string) (string, error) {
	for _, part := range strings.Split(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ">")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}
		target = strings.TrimPrefix(target, "<")
		if !strings.HasPrefix(target, c.base+"/") {
			return "", errForeignPage
		}

		return target, nil
	}

	return "", nil
}
