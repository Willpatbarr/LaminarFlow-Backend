# 12. A team's boards share their columns

Status: Accepted — 2026-12-29

## Context

Columns belong to a board and a board to a project (0025), so a team with four projects set its
columns up four times, and they drifted. People think of the columns as the team's, like its
statuses.

## Decision

A team may have columns of its own (`team_column`, 0062). From the first time they are saved,
every board of the team holds a copy, and a write to the team's columns or to any one board's
changes them all in one transaction. Until then nothing is different.

The boards keep their own rows. Clients that know nothing of this read and edit boards as before,
and a column keeps the id they hold. It is also what will let one project have its own columns
later: a board that stops being copied to.

A column's statuses have an order of their own. It groups the column's tickets, and the first is
what a ticket dropped there becomes.

## Consequences

* Saving the first time replaces any differences between a team's boards. `differ` in
  `GET /teams/{id}/board-columns` says how many boards that is, so a client can say so first.
* A team's boards cannot differ yet, including two boards of one project.
* Reordering the team's statuses no longer reorders them inside a column.
