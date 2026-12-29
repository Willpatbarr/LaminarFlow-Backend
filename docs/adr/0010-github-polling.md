# 10. GitHub is polled, not listened to

Status: Accepted — 2026-12-28

## Context

A ticket's progress happens on GitHub: a branch is pushed, a pull request opens, CI passes or
fails, the work lands on `main`. People had to look there for it, and move the ticket by hand.

GitHub offers webhooks for this. They need an address GitHub can reach, and the server has
none: it is on a tailnet and a home network, and is meant to stay there (ADR 0002,
`docs/deploy.md`).

## Decision

### 1. The server asks

One goroutine in the server reads each configured repository on a timer. It makes outbound
requests only, so nothing new is exposed. Most reads find nothing, and those are cheap: each
carries the last `ETag`, and GitHub does not count a `304` against the rate limit.

Webhooks can be added later. They would feed the same tables; a poll would still be needed to
catch what was sent while the server was down.

### 2. Four feeds, and where each was read up to

Branch pushes, pull requests, commits on the default branch, and workflow runs. Pushes come
from the repository activity feed rather than from CI runs, because a repository may run CI
only on `main`. `github_feed` keeps a cursor per feed, and a read pages back until it reaches
it, up to ten pages, so downtime loses nothing short of 500 items. The commit feed is the
exception: GitHub lists commits by date, so a branch of older commits merged today sits below
ones already read. There the server asks what lies between the last commit seen and the newest.

A feed read for the first time records links and CI but no events. Connecting a repository
does not replay its history onto the board. That read takes one page, so an older pull request turns
up whenever someone next comments on it; `github_feed.first_read_at` is how its merge, long ago, is
told from one that just happened.

Reviews have no feed. A pull request's are asked for when it changes, which being approved is, and
only if it names a ticket.

### 3. Tickets are found by their id

`LBE-84` in a branch name, a pull request's title, or a commit's first line. No repository is
tied to a project: ids are unique in a workspace, and one repository can hold several
projects' tickets.

A pull request from a fork is ignored. On a public repository anyone can open one, with any
ticket id in its title. Anyone can approve one there too, so only a review from someone with access
to the repository counts.

### 4. It acts as one account

`GITHUB_ACCOUNT` names it. Every read and write goes through the ordinary services as that
account, so polling reaches that account's teams and no others (ADR 0009). The activity log
says the change came through GitHub.

### 5. Configured in the environment

The token is a credential for the operator's GitHub account, so it lives where the database
password does, not in a table that a backup carries. All three settings are set together or the
server refuses to start: polling that is quietly off looks just like GitHub being quiet.

## Consequences

* News arrives up to a minute late.
* One token and one account serve the whole server. A second person's private repositories
  need the token to reach them.
* Force-pushing the default branch can remove the last commit seen. The newest fifty are then
  linked instead, without events: old work under new shas is not news.
