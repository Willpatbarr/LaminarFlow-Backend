# Realtime — the change feed

`GET /api/v1/ws` upgrades to a WebSocket and pushes a message whenever something you may see
changes: a ticket, document, comment and the rest, in a team you are a member of. LAM-66, and
ADR 0009 for who receives what. The reasoning is in
[ADR 0005](adr/0005-in-process-change-feed.md); this file is the contract.

It is **not in `openapi.json`**: the OpenAPI document cannot describe an upgrade, so this
page is the only description, and the raw-route tests in `internal/api/realtime_test.go`
(`TestRawRoutesCarryTheVersionPrefix`, `TestEveryRawRouteRefusesAnUnauthenticatedCaller`)
are the only guards on the route. Within v1 it is additive-only like everything else
(ADR 0003): new event types and new members may appear, and a client ignores what it does
not know.

## What it is, and is not

A **hint with the full row attached**, delivered best-effort. It is not a log: there is no
replay, no sequence number and no resume cursor. A client that missed something — it was
offline, the server restarted, it was dropped for being slow — learns of it by **listing
again after it reconnects**. Treat every connection as "list, then apply what arrives".

## Connecting

    GET /api/v1/ws
    Upgrade: websocket

**Authentication** is `auth.Authenticate`, at the handshake, like every other endpoint: the
session cookie (a browser cannot set headers on a WebSocket, so this is the path that
matters) or `Authorization: Bearer lam_…`. The credential is not checked again; a session that
ends keeps its socket until the connection does (ADR 0005).

**Origin.** When the request has an `Origin` header, its host must equal the request's
`Host` header (scheme and port are compared as part of the host; case is ignored). No
`Origin` — a script, `curl`, a test client — is allowed. Behind a reverse proxy the proxy must
pass the browser's `Host` through, or every browser is refused.

| Refusal | Status | `code` | When |
| --- | --- | --- | --- |
| Cross-origin | `403` | `origin_not_allowed` | `Origin` names another host (also `null`, and anything unparseable). Checked first |
| No or bad credential | `401` | `unauthorized` | Nothing, an unknown cookie, an invalid token |
| No workspace | `403` | `no_workspace` | Valid credential, account in no workspace |
| Token without a read scope | `403` | `insufficient_scope` | An API token holding neither `ticket:read` nor `team:read` (LAM-129). Checked after the credential, before the upgrade |
| Not an upgrade | `426` | — | Signed in, but a plain GET |
| Shutting down | `503` | `service_unavailable` | The server is closing |

All but `426` are the ordinary error envelope (`docs/api-errors.md`), and all happen
**before the upgrade completes**, so a browser sees a failed handshake, not a socket that
opens and closes.

**Token scopes (LAM-129).** A session receives every event. A token receives only the events
whose resource its scopes let it read over REST; the rest are not sent to that connection at
all (the `hello` is always sent). The mapping is one table, `eventPermission` in
`internal/api/realtime.go`, and a test fails when an event type has no row:

| Needs | Events |
| --- | --- |
| `ticket:read` | `ticket.*` (including `ticket.document_linked` / `_unlinked`), `document.*`, `document_folder.*`, `comment.*`, `review_request.*`, `activity.created`, `board.*`, `epic.*`, `sprint.*`, `milestone.*`, `label.*` |
| `team:read` | `status.*`, `team.updated`, `team.joined` |
| `project:read` | `project.updated` |

There is no `document:*` or `board:*` scope: those resources use `ticket:read` over REST
too ([api-parity.md](api-parity.md) finding 6). A new event type must be given its read
permission; an unmapped type is delivered to no token (fail closed). The scopes are
those the token holds when the connection is made. Revoking the token closes its open
sockets (see Lifetime).

**A token with none of the needed scopes is refused**, `403 insufficient_scope`, before the
upgrade, rather than accepted and left silent: a socket that can only ever deliver `hello`
looks healthy while being useless, and an early refusal tells the client author what is
missing. A token with only `team:read` can connect and receives `status.*` events alone.

**Who receives an event (ADR 0009).** Each event goes only to the accounts that may see what it
is about, decided when it is sent - not when the socket opened:

| Events | Reach the members of |
| --- | --- |
| `ticket.*`, `activity.created` and `comment.*` on a ticket | the ticket's team |
| `status.*`, `team.updated`, `label.*`, `project.deleted` | the team (`team_id`) |
| `project.updated`, `board.*`, `epic.*`, `sprint.*`, `milestone.*`, `document_folder.*` | the project's team (`project_id`) |
| `document.*`, `review_request.*`, and `comment.*` / `activity.created` on a document | whoever may see the document (below) |
| `ticket.document_linked` / `_unlinked` | whoever may see both the ticket and the document |
| `dashboard.updated`, `team.joined` | the one account, on every device |

A document filed under a project or a team is its team's; a document with neither is its
creator's and their teammates' (or, with no creator, the workspace owner's). Deletes are
addressed by what survives them, so the people who could see the row a moment before hear of
its going. Someone who joins a team receives its events from that moment, on the sockets they
already have open (see `team.joined`); nothing of a team reaches anyone outside it. An event
whose subject cannot be determined is sent to nobody. The connection's workspace, the one
`GET /api/v1/auth/me` reports, is still where it listens: another workspace's events never
reach it.

## Frames

The server sends **text frames, one JSON object each**. The client sends nothing: a data frame
from the client closes the connection with status 1008.

### `hello`

The first frame on every connection, before any event:

    {"type":"hello"}

An open socket is not a working one — a proxy that accepts the upgrade and buffers shows up as
a connection that never delivers. Once `hello` has arrived the whole path works; it is also the
moment to **list** (events that arrive while you list are applied by version, so the order
does not matter).

### Events

    {
      "type": "ticket.updated",
      "ticket_id": "8b1c…",
      "version": 6,
      "actor_id": "4f0e…",
      "at": "2026-10-13T17:02:11.482913Z",
      "ticket": { …TicketBody… }
    }

| Member | Meaning |
| --- | --- |
| `type` | `ticket.created`, `ticket.updated`, `ticket.archived`, `ticket.unarchived` |
| `ticket_id` | The ticket's id; equals `ticket.id` |
| `version` | The ticket's version **after** this change; equals `ticket.version` |
| `actor_id` | The account that made the change; equals `ticket.updated_by` |
| `at` | The ticket's `updated_at` after the change, UTC |
| `ticket` | The whole ticket, in **exactly the shape of `TicketBody`** (`GET /tickets/{id}`) — same members, same nullability — except for the `$schema` link huma adds to an HTTP response. It is built by the same function, so the two cannot drift |

`ticket` is complete for **every** type, archive included. An archived ticket is otherwise
unreadable (`GET` answers `ticket_not_found`), so the event is the only place a client sees it
at its archived version.

A create replayed with the same `Idempotency-Key` ([api-conventions.md §10](api-conventions.md))
writes nothing and publishes nothing: one `ticket.created` per ticket, however many times the
request is retried. The same holds for `POST /documents` and `POST /comments`: one `document.created` or `comment.created` each, and for every other create (LAM-127): one `epic.created`, `status.created`, `board.created` and so on.

### What a client does with an event

1. **`created`, `updated`, `unarchived`:** upsert `ticket` if `version` is greater than the
   local copy's. Equal or lower: ignore it. That covers your **own write** — the response to a
   `PUT` already told you the new version (`ETag`), so its echo arrives at a version you hold.
2. **`archived`:** remove the ticket locally (if `version` is not older than the local copy).
3. **Any type you do not know:** ignore.

Events from different writers are not ordered: version 3 can arrive before version 2. The rule
above makes that harmless — and a ticket that was archived at 3 and restored at 4 ends up
present at 4 whichever order they arrive in, provided the client keeps a tombstone of the
archive's version for the length of a list, or simply re-lists on doubt.

Only **successful** writes publish. A write refused with `409` or `404` changes nothing and
says nothing.

## Lifetime

* The server **pings every 30 seconds** and closes a connection that has not answered within
  10. A browser answers pings by itself.
* A connection whose client reads too slowly — 64 frames queued, or a write stalled for 10
  seconds — is **closed by the server** (abnormal closure, no close frame). Reconnect and list.
* On server shutdown every connection receives a close frame with status 1001 (going away).
* Joining a team takes effect at once: no reconnect is needed (ADR 0009).
* When the credential a connection was opened with ends, the connection receives a close frame
  with status **4401** and a reason (LMFS-68): `account_deleted` (`DELETE /accounts/me`, every
  socket of the account on every device), `signed_out` (`POST /auth/logout`, the sockets of that
  one session) or `token_revoked` (`DELETE /auth/tokens/{id}`, the sockets of that token). Do not
  reconnect with the same credential: the handshake answers `401`. Show sign-in instead. A
  session that simply expires is still noticed only at the next connect.
* A client that sees any other close or error: reconnect with backoff, wait for `hello`, list.

## Status events (LAM-83)

`status.created`, `status.updated` and `status.deleted` carry `type`, `actor_id`, `at` (server
time), `team_id`, `status_id` and `status` (the whole `StatusBody`; on `deleted`, the status as it
was). They have **no** `ticket_id`, `version` or `ticket`. A reorder sends `status.updated` for
each status whose position changed. A delete that moves tickets also sends one `ticket.updated`
per moved ticket (archived ones included) at their new version. It also sends one `board.column.updated` for every board column that showed the status (LAM-134): the status is gone from its `status_ids`, and the column may now be empty. The column is not re-pointed at `move_to`. Apply `status.*` by upsert or
remove on `status_id`; there is no version, so re-list on doubt.

## Team and project events (LAM-149, LAM-199)

`team.updated` (from `PUT /teams/{id}`, and since LAM-199 also from `POST /teams`, so a new team reaches the creator's other open clients - nobody else is in it yet; an idempotent replay announces nothing) carries `type`, `actor_id`, `at`, `team_id` and `team` (the whole
`TeamBody`). `project.updated` (from `PUT /projects/{id}` and `POST /projects`, likewise) carries `type`, `actor_id`, `at`, `team_id`,
`project_id` and `project` (the whole `ProjectBody`, the same as `GET /projects/{id}` answers, with its `board_id` and `columns`;
`board_id` is null only when the project has no board). Neither has a
version: upsert on the id and re-list on doubt. The MCP tools `create_team` and `create_project` announce the same frames. Needs `team:read` / `project:read`.

`project.deleted` carries `project_id`, `team_id` and `project` (as it was, its board included). The project's tickets,
epics, sprints, milestones, boards, folders and saved views (LFS-86: every view whose `project_id` is
the project, anyone's) went with it and are **not** announced one by one: drop them, or list again.
Saved views have no events of their own, so this frame is the only word a client gets that they are gone. Its documents moved to the team and are announced first, as
`document.updated`. Its box is taken off every dashboard that had one, and each owner gets a
`dashboard.updated` after this frame. Needs `project:read`.

## Board events (LAM-85)

`board.created`, `board.updated`, `board.deleted` and `board.column.updated` carry `type`, `actor_id`,
`at` (server time), `project_id`, `board_id` and `board` (the whole `BoardBody`, every column with
its `status_ids`; on `deleted`, the board as it was). `board.column.updated` also carries
`column_id` and `column` (the `ColumnBody`). They have **no** `ticket_id`, `version` or `ticket`.

| Write | Event |
| --- | --- |
| create-board | `board.created` |
| rename-board, reorder-columns, delete-column | `board.updated` (the delete's `board` no longer has the column) |
| add-column, update-column, set-column-statuses | `board.column.updated` |
| any of the column calls above, when the team's boards share columns (ADR 0012) | also `board.updated` for each of the team's other boards |
| save-team-board-columns | `status.updated` for each status whose place in the team's order changed, then `board.updated` for every board of the team |
| create-status (per board of the team: the column it joined; LAM-202) | `board.column.updated` |
| delete-status (per column that showed it) | `board.column.updated` |
| delete-board | `board.deleted` |

There is no version: replace the board (or the column) you hold with the one in the event, and re-list on
doubt. A ticket move (`POST /tickets/{id}/move`) is an ordinary `ticket.updated` at the new version,
with the new `status_id` and `position` in `ticket`. When a move had to renumber the target column (no
whole number between two neighbours), every other ticket whose `position` changed is written like an edit
(version + 1) and gets its own `ticket.updated`, sent before the moved ticket's. Apply them by version as
usual; no new event type.

## Hierarchy and label events (LAM-93)

`epic.*`, `sprint.*`, `milestone.*` and `label.*` (each `created`, `updated`, `deleted`) carry `type`,
`actor_id`, `at` (server time) and the resource under its own name, whole, as its REST body (`EpicBody`,
`SprintBody`, `MilestoneBody`, `LabelBody`; on `deleted`, the resource as it was). Epic, sprint and milestone
events also carry `project_id` and `epic_id` / `sprint_id` / `milestone_id`; label events carry `team_id` and
`label_id`. They have **no** `ticket_id`, `version` or `ticket`. There is no version: replace the resource you
hold, and re-list on doubt.

| Write | Event |
| --- | --- |
| create-epic, create-sprint, create-milestone, create-label | `<resource>.created` |
| update-epic, update-sprint, update-milestone, update-label | `<resource>.updated` |
| delete-epic, delete-sprint, delete-milestone, delete-label | `<resource>.deleted` |
| add-ticket-to-sprint, remove-ticket-from-sprint | `ticket.updated` (version + 1), only when membership changed |
| a ticket create or update that carries `epic_id`, `milestone_id` or `label_ids` | the usual `ticket.created` / `ticket.updated`, with those members in `ticket` |

A delete does **not** rewrite the tickets that pointed at the resource, so no `ticket.updated` follows and
their `version` does not move. The database nulls `epic_id` / `milestone_id` and drops the label from
`label_ids`; a client applies the same to the tickets it holds when it sees `epic.deleted`,
`milestone.deleted` or `label.deleted`, and a re-list shows the same. A sprint delete drops the memberships
the same way (read through the `sprint` filter, so a re-list shows them).

## Document events (LAM-87)

`document.created`, `document.updated`, `document.archived` and `document.unarchived` carry
`type`, `document_id`, `version` (the document's version after the change), `actor_id`, `at` (the
document's `updated_at`, UTC) and `document` — the whole document in exactly the shape of
`DocumentBody` (`GET /documents/{id}`). `project_id` and `team_id` are set when the document is
filed under one. A `PUT` that moves a document to another project, or takes it out of its project
(LAM-138), arrives as `document.updated` with the new `project_id` (null when team-wide). They have **no** `ticket_id` or `ticket`.

Apply them as ticket events are applied: upsert `document` if `version` is newer than the local
copy's, remove it on `archived`. `document` is complete on `archived` — the archived document
(`archived_at` set) is otherwise unreadable. Only successful writes publish.

## Document folder events

`document_folder.created`, `document_folder.updated` and `document_folder.deleted` carry `type`,
`folder_id`, `project_id`, `actor_id`, `at` (the folder's `updated_at`, UTC) and `document_folder`
— the folder in the shape of `FolderBody` (`GET /document-folders/{id}`); on `deleted`, the folder
as it was. There is no `version`: a folder has none, so apply them as label events are applied,
upsert on `created` / `updated` and remove on `deleted`.

Deleting a folder deletes nothing it held. Its documents and sub-folders move into its parent, and
each is announced before the folder's own `document_folder.deleted`: every live document moved as
`document.updated` (its `version` rises, its `folder_id` is the parent's), every sub-folder moved as
`document_folder.updated`. A client that applies those has nothing left to fix when the delete
arrives; one that missed them re-lists.

A document's own folder change is part of the document: a `PUT` that sets `folder_id`, or moves the
document to another project (which takes it out of its folder), arrives as `document.updated`.

## Ticket-document link events (LAM-111)

`ticket.document_linked` and `ticket.document_unlinked` carry `type`, `ticket_id`, `document_id`,
`project_id` (the ticket's), `actor_id` and `at` (server time). They have **no** `version`, `ticket` or
`document`: a link is neither's version. Apply one by adding or removing `document_id` in the linked
documents you hold for `ticket_id` (and `ticket_id` in the document's linked tickets); re-fetch
`GET /tickets/{id}` or `GET /documents/{id}` on doubt.

Only a link that actually changed publishes: a repeated `POST` or `DELETE` (both 204) is silent. Archiving
or unarchiving either end publishes its own `*.archived` / `*.unarchived` and leaves the link alone.

## GitHub events

`ticket.github_updated` says a ticket's branches, pull requests, commits or CI runs on GitHub changed
(ADR 0010). It carries `type`, `ticket_id`, `project_id`, `actor_id` (the account GitHub is followed
as) and `at`, and has **no** `version` or `ticket`: the ticket itself did not change. If you are showing
that ticket's GitHub status, read `GET /tickets/{id}/github` again; if you are showing its project's
board, `GET /projects/{id}/github`, once for a run of events; otherwise ignore it. At most one per ticket
per poll. A ticket that a GitHub rule moved publishes `ticket.updated` like any other move,
and its `activity.created` has a `via_token` of `{"id": null, "label": "GitHub"}`.

## Comment events (LAM-99)

`comment.created`, `comment.updated` and `comment.deleted` carry `type`, `comment_id`, `actor_id`, `at`,
`comment` — the whole comment in exactly the shape of `CommentBody`, `via_token` included (LFW-109, see
[activity.md](activity.md)) — and the comment's parent as
`ticket_id` or `document_id` (exactly one). On `comment.deleted`, `comment` is the comment as it was and
`at` is server time; otherwise `at` is the comment's `updated_at`. They have **no** `version` (a comment
has none) and no `ticket` or `document`: the parent did not change. **Dispatch on `type`, not on the
presence of `ticket_id`** - a `comment.*` event is not a ticket event.

Apply one to the thread you hold for that parent: add `comment` on `created` (skip it if its `id` is
already there - your own write arrives as an event too), replace by `id` on `updated`, remove by `id`
on `deleted`. There is no ordering token, so on doubt re-list with `POST /comments/list`. Only a
successful write publishes; a create replayed with its `Idempotency-Key` does not.

Comments on a ticket or document that is later archived publish nothing: the parent's own
`*.archived` event is the signal to hide the thread, and `*.unarchived` brings it back.

## Review request events (LAM-113)

A review request is a comment (see [review-requests.md](review-requests.md)), and has two events of its own:

* `review_request.created` - `POST /review-requests`.
* `review_request.updated` - `PUT /review-requests/{id}` that changed the `review_status`, and also an approved
  request going stale (LAM-122), a request re-anchored to a field when its document became an aspect
  (LAM-136; `field_id` and the offsets are in the body), and a request whose offsets moved with its words
  because the text before it was edited (LFW-100; a plain comment that only moved is not announced): published after the `PUT /documents/{id}` that sent it back to `pending` commits,
  with `stale_reason` set in the body and the document write's account as `actor_id`. One event per request, after
  the `document.updated` of that write. Setting the status
  it already has publishes nothing, nor does a refused write.

Both carry `type`, `comment_id` (the request's id), `document_id`, `actor_id`, `at` (the request's `updated_at`, which a status change moves; `edited_at` is the body edit alone)
and `review_request` - the whole request in exactly the shape of `ReviewRequestBody`, `reviewers` included. Like
`comment.*` they have **no** `version`, no `ticket` and no `document`; dispatch on `type`.

Apply one to the review requests you hold for that document: upsert by `id`. The request is also a comment
in the document's thread, so a client that keeps both lists keys them by `id`. A **body edit or a delete** goes
through the comment endpoints and publishes `comment.updated` / `comment.deleted`, whose `comment.review_status`
is non-null for a review request: remove by `id` from both lists on `comment.deleted`. A `comment.updated` carries `edited_at` (a body edit) but does
not carry `reviewers` or `anchor_text`; keep what you hold. On doubt, re-list with `POST /review-requests/list`.

## Attachment events (LFW-102)

`attachment.created` and `attachment.deleted` carry `type`, `attachment_id`, `actor_id`, `at`,
`attachment` - the attachment in exactly the shape of `AttachmentBody` (`POST /attachments`; on
`attachment.deleted`, the attachment as it was) - and its owner as `ticket_id` or `document_id`
(exactly one). `at` is the attachment's `created_at` on `created` and server time on `deleted`. They
have **no** `version` and no `ticket` or `document`: the owner did not change. They reach whoever
can see the owner, and need `ticket:read`.

Apply one to the attachment list you hold for that owner: add `attachment` on `created` (skip it if
its `id` is already there - your own upload arrives as an event too), remove by `attachment_id` on
`deleted`. There is no ordering token; on doubt re-list with `POST /attachments/list`.

`POST /attachments` and the MCP upload address (`prepare_attachment_upload`) publish
`attachment.created`; `DELETE /attachments/{id}` publishes `attachment.deleted`. An upload replayed
with its `Idempotency-Key`, and a refused write, publish nothing. Attachments of a ticket or document
that is archived publish nothing: the owner's own `*.archived` event hides them. Older servers send
neither event, so a client that may talk to one should still re-list when it opens an owner.

## Saved view events (LFS-77)

`saved_view.created`, `saved_view.updated` and `saved_view.deleted` carry `type`, `saved_view_id`,
`team_id`, `actor_id`, `at` and `saved_view` - the view in exactly the shape of `SavedViewBody`
(`GET /saved-views/{id}`; on `saved_view.deleted`, the view as it was). `at` is the view's
`updated_at`, or server time on `deleted`. There is no `version`: apply them by upsert on `created` /
`updated` (a view you did not hold is added) and remove by `saved_view_id` on `deleted`. Need
`ticket:read`.

Who receives them follows who can open the view:

* a **shared** view (`is_shared` true): everyone who can reach its team;
* a **private** view: only its owner's own connections, on every device (as `dashboard.updated`).

`PUT /saved-views/{id}` that makes a shared view private is announced to the team as
`saved_view.deleted` (with the view as it was, still shared), then to the owner as
`saved_view.updated`; the owner's client removes it and adds it back. Making a private view shared
is a `saved_view.updated` to the team, which members who never held it add. A create replayed with
its `Idempotency-Key` publishes nothing. Older servers send none of these, so a client that may talk
to one should keep re-listing views when it reconnects.

## Activity events (LAM-89)

`activity.created` announces one entry of the activity log (`POST /activity/list`, [activity.md](activity.md)). It
carries `type`, `activity_id`, `actor_id`, `at` (the entry's `created_at`), `activity` - the whole entry in exactly
the shape of `ActivityBody`, `name_before` / `name_after` and `via_token` included - and the entity it is about as `ticket_id` or `document_id` (exactly one). It has **no**
`version`, `ticket` or `document`: the entity's own event says what it looks like now.

It is published right after the `ticket.*` or `document.*` event of the write that made the entry, one event per entry
(a write that changes a title and a status makes two), and only after the commit. Entries are immutable, so there is no
`activity.updated` or `activity.deleted`. Apply one to the history you hold for that entity: add `activity` at the top
(skip it if its `id` is already there). A ticket's status change from a status delete, and a board drop into another
column, each publish theirs too. On doubt, re-list.

## Dashboard events

`dashboard.updated` carries `version` and `dashboard`, the body of `GET /dashboard` whole. A
dashboard is its owner's alone, so only connections signed in as that account receive it, on
every device (`Hub.PublishTo`). Apply it when
its version is newer than your copy. The MCP dashboard tools announce the same frame, which is how a
change an agent makes shows up in the open app. Deleting a project announces it to every account that
had the project on its dashboard, with the deleter as `actor_id`. A change that leaves the dashboard as it was is not
announced. Needs `ticket:read`.

## Team joined (ADR 0009)

`team.joined` carries `type`, `actor_id` (the joiner), `at` (server time), `team_id` and `team` -
the whole `TeamBody`, `my_role` included. It is sent to the joining account's own connections,
on every device, after `POST /teams/join` made them a member (not when they were one already),
and to nobody else. **On `team.joined`, list again** - teams, projects, and whatever else you
hold: every list you have was made before you could see this team. Events of the team reach the
same connections from then on, with no reconnect. Needs `team:read`.

`team.updated` goes to every member, so its `team.my_role` is null; read your role from the
lists or from `team.joined`.

## Not here yet

No per-connection filtering (a project, a status), no events for resources other than tickets, statuses, boards, epics, sprints, milestones, labels, documents, document folders, comments, review requests, attachments, saved views and activity,
no client-to-server messages, no resume. Each is additive.
