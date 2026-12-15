# 9. Team membership is the access rule; teams are joined by invite code

Status: Accepted — 2026-12-15 (no ticket; Will's request). Supersedes ADR 0004 §1 ("can read
everything in it") and its first Consequence, and ADR 0005 §5 and its "the workspace is not
refreshed" Consequence. The rest of both stands.

## Context

Will: "currently anyone who makes an account joins as part of all the teams the server
currently has. I want it to be where by default a user has joined no teams. and then through an
invite code a user can add an existing team to their teams. not a link though. just a code that
they input and it adds them to the team. which means I also need to be able to see and give that
code to people if I am an admin of a team."

Until now every read and write was scoped by `workspace_member` (ADR 0004), and nothing wrote
`team_member` (0021), which existed with a role column no code read. Registration joins the one
workspace, so every account saw every team. The change feed delivered each event to every
connection of the workspace, resolved once at connect (ADR 0005 §5).

## Decision

### 1. `team_member` decides; `workspace_member` only says where you live

Everything a team owns - the team, its statuses, labels, aspect types and fields, saved views,
team settings, projects and all beneath them (boards, columns, epics, sprints, milestones,
folders, tickets, their links, comments, attachments and the file bytes, activity), its
documents and their comments, review requests and attachments - is readable and writable only by
a member of that team, any role. Outside the team the answer is exactly the one a missing row
gets: the same status and the same code, so nothing reveals that a thing exists. Lists simply do
not contain it; a list filter naming another team's ids finds nothing.

Workspace membership still decides three things: which workspace `me` reports (unchanged,
ADR 0004), creating a team in it, and workspace-level settings. Registration still joins the
workspace and now joins no team. Such an account can create a team, enter a code, and use its
own account, dashboard, tokens and settings; every list of team things is empty for it.

**Writes that name a second object** follow the same rule: a status, label, epic, milestone,
sprint, folder, board, aspect type or document from a team the writer is not in is refused as a
missing one; an assignee or a reviewer must be a member of the team concerned (for a team-less
document, someone the document rule below admits); a ticket links only to a document the caller
can see; a document moves only into a project of a team the writer is in.

**Idempotent replays** are scoped by the same rule (the original creator who can no longer see
the parent gets not found, not the row). **Conflict bodies** return the current row only to
someone who can reach it - unchanged, since the precondition is checked after the scope.

### 2. One definition, enforced

The rule is a handful of SQL fragments in `internal/account/access.go` - `InTeam`,
`InProjectTeam`, `CanSeeTicket`, `CanSeeDocument`, `SharesTeam`, `InWorkspace`,
`IsWorkspaceOwner`, `RoleIn` - composed into every scoping predicate the way `WorkspaceOf`
already was, so an `UPDATE` carries the same predicate a `SELECT` does. `sqlguard` now grants no
production package but `internal/account` (and `internal/export`, for its zip) a read of
`workspace_member` or `team_member`: a new query cannot quietly write a second copy of the rule.
`team_member` is written only by `internal/account` (`AddTeamMember`, the owner promotion).

### 3. Documents with no team and no project

A workspace document (neither `team_id` nor `project_id`) is visible to its creator and to
anyone who shares at least one team of the document's workspace with the creator. With
`created_by` null - written by server code, or its creator deleted - it is visible only to an
owner of its workspace: nobody else can be shown to have a claim on it. Comments, attachments,
search hits, review requests and feed events on it follow the same rule (`CanSeeDocument`).

### 4. The members list is teammates

`POST /members/list` returns the people who share a team with the caller, plus the caller. The
filter field `team` (a uuid set: `{"field":"team","op":"eq","value":"<team id>"}`) narrows it to
one team, and finds nobody for a team the caller is not in. A ticket or comment may still carry
the id of someone outside that set; those bodies carry ids only, so nothing breaks - a client
shows an unresolved id as unknown.

### 5. Invite codes

One current code per team, in `team_invite_code` (its own table, so no statement that reads
`team` - and nothing that copies it - can carry the code). An owner or admin reads it
(`GET /teams/{id}/invite-code`, made on the first read) and replaces it
(`POST /teams/{id}/invite-code/replace`); the replace is an `UPDATE` of the one row, so the old
code stops working in the same statement. A member gets `403 not_team_admin` - they may see the
team, so that reveals nothing; a non-member gets `404 team_not_found`. `my_role` on every team
body tells a client whether to offer the code.

Anyone signed in enters a code at `POST /teams/join {code}` and becomes a `member`, answered
with the team. Already a member: success, role unchanged. Any code that opens no team -
malformed, replaced, never issued - is one `404 invite_code_not_found`.

* **Shape.** 10 characters from `23456789ABCDEFGHJKMNPQRSTUVWXYZ` (no 0, O, 1, I or L), drawn
  with `crypto/rand` (`rand.Int`, so no modulo bias): about 49.5 bits. Shown grouped,
  `ABCDE-FGHJK`; accepted in any case, with spaces and dashes ignored. Stored ungrouped.
* **Stored readable, not hashed.** An owner or admin must be able to read the current code again
  to hand it out, and a hash cannot be read back. The code is therefore a credential at rest,
  like a session that was never hashed: it is never logged, appears in no other response, event,
  activity entry or export (the export skips the table even for the operator's `cmd/export`),
  and the table is read only by `internal/team` (sqlguard). Replacing it is the recovery when
  one gets out.
* **Throttle.** Wrong codes count per account, in memory: 10 in 10 minutes, then
  `429 invite_code_throttled` with `Retry-After` until the oldest ages out. One process
  (ADR 0005), so in memory is enough; a restart forgets, which buys an attacker nothing near
  the 31^10 space.
* **Session only.** Reading, replacing and joining refuse API tokens with
  `403 insufficient_scope`. `team:read` and `team:write` act within the teams a token's owner is
  already in; handing out access to a team, or choosing to enter one, plainly fits neither. There
  are no MCP tools for codes.
* **Lazy.** Codes are made on first read rather than in the migration: generating them in SQL
  would need a second random source and a second copy of the alphabet, and a team nobody invites
  to never needs one.

### 6. Roles

Creating a team makes the creator its `owner` in the same transaction. A join by code is a
`member`. Deleting an account that is a team's only owner promotes the earliest `admin`,
otherwise the earliest member (`team_member.created_at`, then account id); a team with nobody
left stays as it is. The delete is never blocked. Removing members, changing roles and limiting
registration are not built.

### 7. The migration (0058): nobody loses access

Every current workspace member becomes a member of every team of that workspace, with the
workspace role (a workspace owner owns the teams). A workspace with no owner row gives its
earliest member the owner role on its teams. Rows that already exist are not overwritten. The
membership's `created_at` is the workspace membership's, so "earliest" keeps meaning who came
first. Down drops the code table and leaves `team_member` alone: the code before this release
never read it for access, and deleting it would also delete memberships made since, which a
second Up could not reconstruct.

### 8. The change feed decides per event, at send time

Replaces ADR 0005 §5. The hub still groups connections by the workspace `me` reports (a cheap
first cut), but `Publish` now asks an **audience** once per event: the distinct accounts
connected in that workspace go to one SQL statement (`account.Service.Audience`) built from the
same fragments, and only the admitted accounts' connections get the frame. One query per event,
never one per socket; it runs after the commit, so someone who joined a moment ago is admitted
with no reconnect, and nobody else hears anything.

What each event is about is one exhaustive table, `eventAudience` in `internal/api/realtime.go`,
held exhaustive by `TestEveryEventTypeHasAnAudience` the way `eventPermission` is. Deletes name
what survives them: a status, label or project delete names its team; a board, epic, sprint,
milestone or folder delete its project; a comment delete its parent. A link event needs both the
ticket and the document. An event whose subject cannot be named - an unmapped type, a lookup that
fails, no audience installed - is delivered to nobody.

`dashboard.updated` and the new `team.joined` are one account's own news and go through
`PublishTo`, which needs no audience. `team.joined` is sent to the joiner's sockets after a join
that added them, carrying the team, and tells the client to list again: everything it holds was
listed before it could see the team. Additive, like every event (ADR 0003).

## Consequences

* **Every list a client hydrates from shrinks to the caller's teams.** Old clients keep working:
  nothing was removed from any shape, `my_role` and `team.joined` are additions, and after the
  migration every existing person is in every existing team. A person who registers after the
  deploy sees an empty app until they create a team or enter a code - the point of the change.
* **Name collisions still say a name exists.** Team names are unique per workspace and project
  keys too (0005, 0054), so `409 team_name_taken` or `project_key_taken` tells a caller that some
  team, or some project, of the workspace already uses that name or key - nothing else about it.
  Making them unique per team instead is a schema and product change, not built here.
* **The audience lookup is on the publishing request**, after its commit, bounded at 5 seconds;
  a failure is logged and the event is dropped (best-effort, ADR 0005 §2).
* **A document that moves to another project or team** is announced to its new audience; the
  people who could see it before and cannot now are not told it left. Their copy is stale until
  they list again. Not built because nothing in this release removes access from someone.
* **An outside collaborator** - in a team but not its workspace, which 0021 allows - can read the
  team over REST, but the change feed still requires a workspace (`no_workspace`). Registration
  always joins the workspace, so this cannot arise yet.
* **`TestAnOutsiderGetsNothing`** (internal/api) is the guard: two teams with one person each, the
  outsider through every REST operation in the OpenAPI document, every MCP tool and every event
  type. A new operation, tool or event type with no row in it fails the test.

## Rejected

* **Workspace owners see every team.** The request was teams by code; an owner who wants in
  enters the code like anyone. The one owner privilege is the team-less, creator-less document,
  which otherwise nobody could see.
* **A code per person, or links.** Will asked for one code he can give out, not a link.
* **Hashing the code.** It must be readable again; see §5.
* **A cache of memberships for the feed.** One query per event over the connected accounts is
  already independent of the socket count, and a cache would need invalidation on every join,
  team create and account delete. Revisit if publishing shows up in a profile.
