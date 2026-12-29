# Activity log (LAM-89)

A history of meaningful changes to tickets and documents: who did what, and when. Written by the change
itself, inside its transaction, and read with one list endpoint. Table `activity` (migration `0043`), owned by
`internal/activity`; `TestNoActivitySQLOutsideThisPackage` keeps it that way.

## Reading it

`POST /api/v1/activity/list` - the usual list conventions (`docs/api-conventions.md`), with one rule of its own:
the filter must hold **top-level `eq` conditions on both `entity_type` (`ticket` or `document`) and `entity_id` (a
uuid), in an `and` group**. A history is always one entity's. `kind`, `actor_id` and `created_at` may narrow it
further; sort and cursor work as everywhere, and the default and only sensible order is newest first.

| Answer | When |
| --- | --- |
| `200` | `items[]` of `ActivityBody`, `next_cursor`, `has_more` |
| `422 filter_invalid` | `entity_type` or `entity_id` missing, not top-level, not `eq`, or malformed. `errors[].location` is `body.filter.entity_type` / `body.filter.entity_id`, one entry per problem |
| `404 not_found` | The entity is absent, archived, or in a workspace you are not a member of: one answer for all three. So an archived ticket's history is hidden until it is restored |

**Token scope: `ticket:read`.** No new scope. Documents already sit under the ticket scopes (`get-document`,
`create-comment`), and a history is a read of the thing it belongs to: a token that may read a ticket or a document
may read what happened to it. There is no write operation; entries exist only as a side effect of the changes below.

## Entry

`id`, `entity_type`, `entity_id`, `actor_id`, `kind`, `field`, `summary_before`, `summary_after`, `name_before`, `name_after`, `via_token`, `created_at`.

* `actor_id` is the account that made the change. A token acts as its owner, so a change made with a token is
  recorded as that account, and `via_token` says which token. Null when the account has since been deleted
  (the history stays) or the write had no account (a document written for a workspace by code, not by a caller).
* `via_token` (LFW-109, migration `0056`) is `{id, label}` of the API token the change was made with, or `null`
  for a change made in a browser or app session. It is what lets a client show "You (via token CI agent)" instead
  of "You" for a change an agent made with the person's own token. `label` is a copy taken when the change was
  made: revoking or deleting the token does not change it. `id` is the token's id (as in
  `POST /api/v1/auth/tokens/list`), and becomes `null` only if the token row itself is deleted (its account was deleted);
  `label` stays. A move made by the team's GitHub rules (ADR 0011) has the label `GitHub` and no `id`: no token
  made it. Nothing secret is sent: not the prefix, not any part of the token. Entries written before
  `0056` have `null`: which token made them was never stored. The same object is on comments and review
  requests (the token the comment was created with; an edit does not change it).
* `summary_before` / `summary_after` are not diffs. For `status_changed`, `assignee_changed`, `parent_changed`
  (the epic), `label_added` (id in `summary_after`), `label_removed` (id in `summary_before`),
  `aspect_type_changed` and the `milestone` field they are the **ids** before and after (null for none), so an entry
  stays true after a rename; resolve names from what you already hold. For `title` and `description` they are the text,
  cut to 200 characters with an ellipsis.
* `name_before` / `name_after` (LAM-137) are set on `status_changed` and, since LAM-204, on `sprint_added` /
  `sprint_removed`: the names of the statuses (or the sprint) in `summary_before` / `summary_after` **as they were
  when the change happened**. It is a snapshot: renaming a status
  later does not rewrite old entries, and deleting one does not erase its name from history. Null for every other
  kind (`sprint_*` always have their name), for "no status", and for entries written before names were stored whose status had already been deleted
  (migration 0048 backfilled the rest). Show `name_*` first and fall back to the live name, then to "a deleted status".
* `created_at` is the transaction's time, so the entries of one write share it; among those the order is arbitrary
  but stable (by `id`).

## What is recorded

| Entity | Kind | When |
| --- | --- | --- |
| ticket | `created` | `POST /tickets` (not a replay of an `Idempotency-Key`) |
| ticket | `status_changed` | `PUT /tickets/{id}`, `POST /tickets/{id}/move` into another status, deleting a status the ticket was moved off |
| ticket | `assignee_changed`, `parent_changed` | `PUT /tickets/{id}` changed `assignee_id` / `epic_id` |
| ticket | `sprint_added`, `sprint_removed` | `POST /sprints/{id}/tickets`, `DELETE /sprints/{id}/tickets/{ticket_id}` (LAM-204): the sprint id in `summary_after` / `summary_before`, its name in `name_after` / `name_before`. A ticket already in (or not in) the sprint writes nothing. Taking an archived ticket out records nothing: its history is hidden until it is restored |
| ticket | `label_added`, `label_removed` | `PUT /tickets/{id}` changed `label_ids`: one entry per label |
| ticket | `field_changed` | `field` is `title`, `description` or `milestone` |
| ticket | `archived`, `unarchived` | `DELETE /tickets/{id}`, `POST /tickets/{id}/unarchive` |
| document | `created` | `POST /documents` (not a replay) |
| document | `field_changed` | `field` is `title`, `project` (LAM-138; ids before and after, null for team-wide) or `fields`: the set of aspect fields that have a value changed (before/after are the sorted field ids, comma-joined) |
| document | `aspect_type_changed` | `PUT /documents/{id}` changed the type: normal to aspect, back, or to another aspect type |
| document | `archived`, `unarchived` | `DELETE /documents/{id}`, `POST /documents/{id}/unarchive` |

Only a change records: a `PUT` that resends the state it replaces writes nothing. **Not recorded:** a document body
save (the text of the body or of a field), a ticket's position within a column, a sprint being deleted (its
memberships go with it), document links,
comments and review requests (they have their own lists and events).

## Live updates

Each entry is announced as `activity.created` on the change feed, after the entity's own event (`docs/realtime.md`).
