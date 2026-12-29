# 11. What GitHub does to tickets is data a team edits

Status: Accepted — 2026-12-28

## Context

ADR 0010 brings in what happened on GitHub. Turning it into ticket moves needs answers that
differ by team and change over time: which status means "in review", whether the first commit on
`main` finishes a ticket or only one that says so, whether failing CI sends work back. Statuses
themselves are the team's to add, rename and delete (0010_status.sql).

## Decision

### 1. Code knows what can happen; rules say what to do

`internal/github` has a list of triggers, and notices them. Everything after that is a row: when
this trigger, and the ticket is in one of these statuses, and the text says it finishes it, and it
is this repository, move the ticket there. Rules are in order and the first that fits acts.

A new kind of trigger or condition is a code change. It does not touch existing rules, and the
trigger column has no CHECK, so it needs no migration.

### 2. Statuses are referenced, never named

A rename changes nothing. A deleted status leaves a rule that says it needs attention and does
nothing. It is never pointed at another status, and a rule whose "from" list has emptied matches
nothing rather than everything.

### 3. Off, test, live

Test mode decides every event and writes down what it would have done. It is where every team
starts. A team that has saved nothing gets suggestions guessed from its status names, and a guess
is not allowed to move anything until a person has saved it as live.

The suggestions finish a ticket on whichever comes first: its pull request approved, merged, or a
commit naming it on the default branch. An approved one goes to a status named like "Merge Ready"
instead if the team has one. A commit need not say "Fixes": this team's own history never does. The
cost is that part of the work landing finishes the ticket, and a team that lands in parts turns
`closing_only` on.

### 4. Every event is answered

`github_event` keeps the outcome, and the reason when nothing moved, in words. "Why did it not
move" is the question automation gets asked most.

### 5. The list is saved whole, against a version

Order is meaning, so adding, removing and reordering are one operation. A save from a stale copy
is refused.

## Consequences

* An automatic move is conditional on the ticket's version. If a person moves it at the same
  moment, the event is decided again from where they put it.
* Rules apply to events as they come. Changing one does not revisit what was already decided.
