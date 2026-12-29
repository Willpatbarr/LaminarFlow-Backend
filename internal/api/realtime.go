/*
╔═ realtime.go ═════════════════════════════════════════════════════════════════════════
║  http handlers · change feed
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      WSPath                 const
║      CodeOriginNotAllowed   const
║      CodeNoWorkspace        const
║      rawRoute              struct
║      ticketFeed            struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewMux         →  rawRoutes · GET /api/v1/ws · POST /mcp
║      registerTickets  →  ticketFeed.publish after each committed write
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/board"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/epic"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/label"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/milestone"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/project"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/sprint"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"
)

// WSPath is the change feed. Not an OpenAPI operation - huma has no model for an
// upgrade - so TestRawRoutesCarryTheVersionPrefix stands in for the document-driven
// guard, and docs/realtime.md for the document.
const WSPath = V1 + "/ws"

// Two codes the upgrade can be refused with that the derived ones do not say. A
// missing or invalid credential is the derived `unauthorized`, as everywhere.
const (
	// CodeOriginNotAllowed: the Origin header names a different host than the request.
	CodeOriginNotAllowed = "origin_not_allowed"
	// CodeNoWorkspace: a valid credential whose account belongs to no workspace, so
	// there is nothing for it to watch.
	CodeNoWorkspace = "no_workspace"
)

// LAM-129. What a connection may be sent is decided by the token's scopes. A session holds
// every permission and receives everything; a token receives an event only if it holds the
// read permission the event's resource needs - the one its REST GET needs - and the upgrade is
// refused with 403 insufficient_scope (CodeInsufficientScope) when it holds none of them, since
// such a connection could never receive anything but the hello.
//
// eventPermission is the one mapping, exhaustive over the realtime event types:
// TestEveryEventTypeHasAReadPermission fails when a type is added to internal/realtime without
// a row here. An unmapped type is delivered to nobody holding a token (fail closed).
var eventPermission = map[string]auth.Permission{
	realtime.TicketCreated:    auth.TicketRead,
	realtime.TicketUpdated:    auth.TicketRead,
	realtime.TicketArchived:   auth.TicketRead,
	realtime.TicketUnarchived: auth.TicketRead,

	// Statuses are read with team:read (GET /teams/{id}/statuses).
	realtime.StatusCreated: auth.TeamRead,
	realtime.StatusUpdated: auth.TeamRead,
	realtime.StatusDeleted: auth.TeamRead,

	// LAM-149. A team or project rename is read with the GET that returns it.
	realtime.TeamUpdated:    auth.TeamRead,
	realtime.ProjectUpdated: auth.ProjectRead,
	realtime.ProjectDeleted: auth.ProjectRead,

	realtime.BoardCreated:       auth.TicketRead,
	realtime.BoardUpdated:       auth.TicketRead,
	realtime.BoardDeleted:       auth.TicketRead,
	realtime.BoardColumnUpdated: auth.TicketRead,

	realtime.EpicCreated:      auth.TicketRead,
	realtime.EpicUpdated:      auth.TicketRead,
	realtime.EpicDeleted:      auth.TicketRead,
	realtime.SprintCreated:    auth.TicketRead,
	realtime.SprintUpdated:    auth.TicketRead,
	realtime.SprintDeleted:    auth.TicketRead,
	realtime.MilestoneCreated: auth.TicketRead,
	realtime.MilestoneUpdated: auth.TicketRead,
	realtime.MilestoneDeleted: auth.TicketRead,
	realtime.LabelCreated:     auth.TicketRead,
	realtime.LabelUpdated:     auth.TicketRead,
	realtime.LabelDeleted:     auth.TicketRead,

	realtime.DocumentFolderCreated: auth.TicketRead,
	realtime.DocumentFolderUpdated: auth.TicketRead,
	realtime.DocumentFolderDeleted: auth.TicketRead,

	realtime.DocumentCreated:    auth.TicketRead,
	realtime.DocumentUpdated:    auth.TicketRead,
	realtime.DocumentArchived:   auth.TicketRead,
	realtime.DocumentUnarchived: auth.TicketRead,

	realtime.TicketDocumentLinked:   auth.TicketRead,
	realtime.TicketDocumentUnlinked: auth.TicketRead,
	realtime.TicketGitHubUpdated:    auth.TicketRead,

	realtime.CommentCreated: auth.TicketRead,
	realtime.CommentUpdated: auth.TicketRead,
	realtime.CommentDeleted: auth.TicketRead,

	realtime.ReviewRequestCreated: auth.TicketRead,
	realtime.ReviewRequestUpdated: auth.TicketRead,

	realtime.ActivityCreated: auth.TicketRead,

	// LFW-102. Attachments are read with ticket:read, as comments are.
	realtime.AttachmentCreated: auth.TicketRead,
	realtime.AttachmentDeleted: auth.TicketRead,

	// LFS-77. Saved views are listed with ticket:read.
	realtime.SavedViewCreated: auth.TicketRead,
	realtime.SavedViewUpdated: auth.TicketRead,
	realtime.SavedViewDeleted: auth.TicketRead,

	realtime.DashboardUpdated: auth.TicketRead,

	// ADR 0009. The account's own news; a token that may list teams may be told to re-list.
	realtime.TeamJoined: auth.TeamRead,
}

// ADR 0009. Who may receive an event is decided per event, at send time: the hub asks
// feedAudience once with every connected account of the workspace, and delivers to those
// that may see what the event is about. eventAudience says what that is, for each type -
// the ids an account must be able to see - and like eventPermission it is exhaustive:
// TestEveryEventTypeHasAnAudience fails when a type has no row. A type with no row, or a
// row that names nothing for this event, reaches nobody.
//
// Deletes name what survives them: a label, status or project delete names its team, a
// board, epic, sprint, milestone or folder delete its project, a comment delete its
// parent - so the audience is the same people who could see the row a moment before.
// dashboard.updated and team.joined go only to one account, through PublishTo, and have
// no audience here: published workspace-wide by mistake, they reach nobody.
var eventAudience = map[string]func(realtime.Event) account.Scope{
	realtime.TicketCreated:    audByTicket,
	realtime.TicketUpdated:    audByTicket,
	realtime.TicketArchived:   audByTicket,
	realtime.TicketUnarchived: audByTicket,

	realtime.StatusCreated: audByTeam,
	realtime.StatusUpdated: audByTeam,
	realtime.StatusDeleted: audByTeam,

	realtime.TeamUpdated:    audByTeam,
	realtime.ProjectUpdated: audByProject,
	realtime.ProjectDeleted: audByTeam, // the project row is gone; its team is not

	realtime.BoardCreated:       audByProject,
	realtime.BoardUpdated:       audByProject,
	realtime.BoardDeleted:       audByProject,
	realtime.BoardColumnUpdated: audByProject,

	realtime.EpicCreated:      audByProject,
	realtime.EpicUpdated:      audByProject,
	realtime.EpicDeleted:      audByProject,
	realtime.SprintCreated:    audByProject,
	realtime.SprintUpdated:    audByProject,
	realtime.SprintDeleted:    audByProject,
	realtime.MilestoneCreated: audByProject,
	realtime.MilestoneUpdated: audByProject,
	realtime.MilestoneDeleted: audByProject,
	realtime.LabelCreated:     audByTeam,
	realtime.LabelUpdated:     audByTeam,
	realtime.LabelDeleted:     audByTeam,

	realtime.DocumentFolderCreated: audByProject,
	realtime.DocumentFolderUpdated: audByProject,
	realtime.DocumentFolderDeleted: audByProject,

	realtime.DocumentCreated:    audByDocument,
	realtime.DocumentUpdated:    audByDocument,
	realtime.DocumentArchived:   audByDocument,
	realtime.DocumentUnarchived: audByDocument,

	// Both ends: someone who can see the ticket but not the document learns nothing of it.
	realtime.TicketDocumentLinked:   audByTicketAndDocument,
	realtime.TicketDocumentUnlinked: audByTicketAndDocument,

	realtime.TicketGitHubUpdated: audByTicket,

	realtime.CommentCreated: audByParent,
	realtime.CommentUpdated: audByParent,
	realtime.CommentDeleted: audByParent,

	realtime.ReviewRequestCreated: audByDocument,
	realtime.ReviewRequestUpdated: audByDocument,

	realtime.ActivityCreated: audByParent,

	realtime.AttachmentCreated: audByParent,
	realtime.AttachmentDeleted: audByParent,

	// A shared view is the team's; a private one goes to its owner through PublishTo and
	// names nobody here, so one published workspace-wide by mistake reaches nobody.
	realtime.SavedViewCreated: audSavedView,
	realtime.SavedViewUpdated: audSavedView,
	realtime.SavedViewDeleted: audSavedView,

	realtime.DashboardUpdated: audNobody,
	realtime.TeamJoined:       audNobody,
}

func audByTicket(ev realtime.Event) account.Scope   { return account.Scope{TicketID: ev.TicketID} }
func audByTeam(ev realtime.Event) account.Scope     { return account.Scope{TeamID: ev.TeamID} }
func audByProject(ev realtime.Event) account.Scope  { return account.Scope{ProjectID: ev.ProjectID} }
func audByDocument(ev realtime.Event) account.Scope { return account.Scope{DocumentID: ev.DocumentID} }
func audNobody(realtime.Event) account.Scope        { return account.Scope{} }

func audByTicketAndDocument(ev realtime.Event) account.Scope {
	if ev.TicketID == "" || ev.DocumentID == "" {
		return account.Scope{}
	}

	return account.Scope{TicketID: ev.TicketID, DocumentID: ev.DocumentID}
}

// audSavedView is the team of a shared view, and nobody for a private one (LFS-77).
func audSavedView(ev realtime.Event) account.Scope {
	if v, ok := ev.SavedView.(savedViewBody); ok && v.IsShared {
		return account.Scope{TeamID: ev.TeamID}
	}

	return account.Scope{}
}

// audByParent is a comment's, an activity entry's or an attachment's ticket or document, exactly one.
func audByParent(ev realtime.Event) account.Scope {
	switch {
	case ev.TicketID != "" && ev.DocumentID == "":
		return account.Scope{TicketID: ev.TicketID}
	case ev.DocumentID != "" && ev.TicketID == "":
		return account.Scope{DocumentID: ev.DocumentID}
	}

	return account.Scope{}
}

// feedAudience is the hub's Audience: the event's scope by type, then one lookup.
func feedAudience(accounts *account.Service) realtime.Audience {
	return func(ctx context.Context, ev realtime.Event, candidates []string) (map[string]bool, error) {
		scope, ok := eventAudience[ev.Type]
		if !ok {
			return nil, nil
		}

		sc := scope(ev)
		if sc.IsZero() {
			return nil, nil
		}

		return accounts.Audience(ctx, sc, candidates)
	}
}

// feedFilter is the hub's allow function for one identity: nil (everything) for a session.
func feedFilter(id auth.Identity) func(string) bool {
	if id.TokenID == "" {
		return nil
	}

	return func(eventType string) bool {
		p, ok := eventPermission[eventType]

		return ok && auth.Allows(id, p)
	}
}

// canWatch reports whether the identity may receive at least one event type.
func canWatch(id auth.Identity) bool {
	allow := feedFilter(id)
	if allow == nil {
		return true
	}

	for t := range eventPermission {
		if allow(t) {
			return true
		}
	}

	return false
}

// feedTimeout bounds the one lookup a publish makes. Generous, because it runs on the
// request's goroutine after the write succeeded and a slow answer delays only that
// response; it is bounded so a stalled database cannot hold the response forever.
const feedTimeout = 5 * time.Second

/*
┏━ rawRoute ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  a handler registered on the mux directly, not through huma
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Method     string
┃      Path       string          composes V1
┃      Handler    http.Handler
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      rawRoutes                     one per process
*/

// Kept as a list, and registered from it, so a guard can walk it. A raw route is
// invisible to the OpenAPI document that TestEveryRouteCarriesTheVersionPrefix and
// TestEveryOperationDeclaresItsAuth read; this list is how they are seen at all. A
// future raw route under V1 goes here, and inherits both tests.
type rawRoute struct {
	Method  string
	Path    string
	Handler http.Handler
}

func rawRoutes(authSvc *auth.Service, accounts *account.Service, hub *realtime.Hub, mcpTools *mcpDeps) []rawRoute {
	// The MCP endpoint is one handler on three methods: POST carries the protocol, and GET and
	// DELETE are registered so the mux answers them (405, in stateless mode) instead of handing
	// the path to the frontend's catch-all, which would answer 200 with the app shell.
	mcpH := mcpHandler(authSvc, mcpTools)

	return []rawRoute{
		{Method: http.MethodGet, Path: WSPath, Handler: feedHandler(authSvc, accounts, hub)},
		{Method: http.MethodPost, Path: MCPPath, Handler: mcpH},
		{Method: http.MethodGet, Path: MCPPath, Handler: mcpH},
		{Method: http.MethodDelete, Path: MCPPath, Handler: mcpH},
		// A prepared upload: the token in the path is the credential (mcp_files.go).
		{Method: http.MethodPut, Path: AttachmentUploadPath, Handler: attachmentUploadHandler(mcpTools)},
	}
}

/*
┌─ api ───────────────────────────────────────────
│  authenticates the upgrade, checks scopes, then hands it to the hub
├─ in ────────────────────────────────────────────
│      authSvc    *auth.Service
│      accounts   *account.Service    names the caller's workspace
│      hub        *realtime.Hub
├─ out ───────────────────────────────────────────
│      http.Handler    401 · 403 before the upgrade
├─ example ───────────────────────────────────────
│      no cookie  →  401 unauthorized, no upgrade
*/

// Every refusal happens before the upgrade, in the ordinary error envelope, so a
// browser sees a failed handshake with a status it can read rather than an open socket
// that closes. Origin is checked before the credential: it costs nothing, and a
// cross-origin page that has no business here should not be able to make the server
// touch the database on its behalf.
//
// Authentication is auth.Authenticate, the call the huma middleware makes, so a
// session cookie and a bearer token both work and a stale cookie does not beat a
// token. A browser cannot set headers on a WebSocket, which is why the cookie is the
// path that matters: it travels because the page and the API share an origin.
//
// The workspace is resolved here, once. It is `me`'s answer - account.Profile - so a
// connection watches exactly the workspace the client was told it is in. A deleted account,
// a signed-out session or a revoked token closes its sockets with code 4401 (LMFS-68); a
// session that expires, or a membership that changes, is not noticed until the next
// connect (ADR 0005).
func feedHandler(authSvc *auth.Service, accounts *account.Service, hub *realtime.Hub) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			writeError(w, NewError(http.StatusForbidden, CodeOriginNotAllowed,
				"the Origin of this request is not the host it was sent to"))
			return
		}

		var cookie string
		if c, err := r.Cookie(auth.SessionCookieName); err == nil {
			cookie = c.Value
		}

		id, err := authSvc.Authenticate(r.Context(), r.Header.Get("Authorization"), cookie)
		if err != nil {
			writeError(w, NewError(http.StatusUnauthorized, defaultCode(http.StatusUnauthorized),
				"this endpoint requires a credential"))
			return
		}

		if !canWatch(id) {
			writeError(w, NewError(http.StatusForbidden, CodeInsufficientScope,
				"this token holds none of the scopes the change feed needs (ticket:read or team:read)"))
			return
		}

		profile, err := accounts.Profile(r.Context(), id.AccountID)
		if err != nil && !errors.Is(err, account.ErrNotFound) {
			log.Printf("realtime: resolve workspace for %s: %v", id.AccountID, err)
			writeError(w, NewError(http.StatusInternalServerError, defaultCode(http.StatusInternalServerError),
				"unexpected error occurred"))
			return
		}
		if profile.WorkspaceID == "" {
			writeError(w, NewError(http.StatusForbidden, CodeNoWorkspace,
				"this account belongs to no workspace, so there is nothing to watch"))
			return
		}

		// The credential is kept with the socket so ending it (sign-out, token revoke,
		// account delete) closes the socket too (LMFS-68).
		credential := id.SessionID
		if credential == "" {
			credential = id.TokenID
		}

		switch err := hub.Serve(w, r, profile.WorkspaceID, id.AccountID, credential, feedFilter(id)); {
		case err == nil:
		case errors.Is(err, realtime.ErrClosed):
			writeError(w, NewError(http.StatusServiceUnavailable, defaultCode(http.StatusServiceUnavailable),
				"the server is shutting down"))
		default:
			// Accept has already answered a request that was not a valid upgrade.
			log.Printf("realtime: serve: %v", err)
		}
	})
}

/*
┌─ api ───────────────────────────────────────────
│  the Origin rule: absent, or the same host
├─ in ────────────────────────────────────────────
│      r    *http.Request
├─ out ───────────────────────────────────────────
│      bool
├─ example ───────────────────────────────────────
│      Origin https://evil.example, Host app.local  →  false
*/

// Absent is allowed because a non-browser client - a script holding a token - sends no
// Origin, and the check exists for browsers: a page on another site can open a socket
// to this one, carrying the visitor's cookies if SameSite permitted. Host only, not
// scheme, which is what the library's own default does as well. "null", which a
// sandboxed frame sends, has no host and is refused.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}

	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}

	return strings.EqualFold(u.Host, r.Host)
}

/*
┏━ ticketFeed ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  publishes a committed ticket write to the hub
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      hub         *realtime.Hub        nil: publishes nothing
┃      projects    *project.Service     says which workspace
┣━ methods ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      publish(ctx, type, actorID, ticket.Ticket)
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      NewHumaAPI                    one per process
*/

// The publish call lives here, in the API layer, because the event's ticket is the REST
// body: asBody is the one mapping from a ticket to its JSON, and internal/realtime
// cannot import this package. Putting the call beside the handler means the shape on
// the socket and the shape in a response are the same function's output.
type ticketFeed struct {
	hub      *realtime.Hub
	projects *project.Service
}

/*
┌─ ticketFeed ────────────────────────────────────
│  tells the ticket's workspace what just changed
├─ in ────────────────────────────────────────────
│      ctx        context.Context
│      kind       string               a realtime.Ticket* type
│      actorID    string
│      t          ticket.Ticket        as the write returned it
├─ example ───────────────────────────────────────
│      archived at version 5  →  ticket.archived, version 5
*/

// Called only after the service call has returned, which is after its commit: an event
// for a write that rolled back would be a lie no re-list could correct, because the
// client would have already applied it.
//
// Best-effort end to end. The workspace is looked up on a context that survives the
// request being cancelled - the write has happened either way - and a failure is logged
// and swallowed: the write succeeded, and a watcher that missed the event re-lists.
func (f ticketFeed) publish(ctx context.Context, kind, actorID string, t ticket.Ticket) {
	if f.hub == nil || f.projects == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), feedTimeout)
	defer cancel()

	workspace, err := f.projects.WorkspaceID(ctx, t.ProjectID)
	if err != nil {
		log.Printf("realtime: no workspace for project %s, %s on ticket %s not published: %v",
			t.ProjectID, kind, t.ID, err)
		return
	}

	f.hub.Publish(workspace, realtime.Event{
		Type:     kind,
		TicketID: t.ID,
		Version:  t.Version,
		ActorID:  actorID,
		At:       t.UpdatedAt.UTC(),
		Ticket:   asBody(t),
	})
	f.publishActivity(workspace, actorID, t.Activity)
}

/*
┌─ ticketFeed ────────────────────────────────────
│  tells a workspace a team's status changed
├─ in ────────────────────────────────────────────
│      workspaceID    string               the team's, already known to the caller
│      kind           string               a realtime.Status* type
│      actorID        string
│      teamID         string
│      st             team.Status          as written; as it was, for a delete
├─ example ───────────────────────────────────────
│      rename  →  status.updated, status.name the new name
*/

// LAM-83. Same rules as publish: after the commit, best-effort, nothing returned. The
// workspace comes from the caller because the status service already resolved it while
// proving the caller could reach the team.
func (f ticketFeed) publishStatus(workspaceID, kind, actorID, teamID string, st team.Status) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:     kind,
		ActorID:  actorID,
		At:       time.Now().UTC(),
		TeamID:   teamID,
		StatusID: st.ID,
		Status:   asStatusBody(st),
	})
}

// publishTeam and publishProject announce a rename as the REST body (LAM-149). After the
// commit, best-effort, as above.
func (f ticketFeed) publishTeam(workspaceID, actorID string, t team.Team) {
	if f.hub == nil {
		return
	}

	// The event goes to every member; the actor's role is not theirs (my_role is null).
	t.MyRole = ""

	f.hub.Publish(workspaceID, realtime.Event{
		Type:    realtime.TeamUpdated,
		ActorID: actorID,
		At:      time.Now().UTC(),
		TeamID:  t.ID,
		Team:    asTeamBody(t),
	})
}

func (f ticketFeed) publishProject(workspaceID, actorID string, p project.Project) {
	f.publishProjectAs(realtime.ProjectUpdated, workspaceID, actorID, p)
}

func (f ticketFeed) publishProjectAs(kind, workspaceID, actorID string, p project.Project) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:      kind,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		TeamID:    p.TeamID,
		ProjectID: p.ID,
		Project:   asProjectBody(p),
	})
}

// publishMoved announces tickets a status delete re-pointed, one ticket.updated each,
// exactly as an edit would be announced.
func (f ticketFeed) publishMoved(workspaceID, actorID string, moved []ticket.Ticket) {
	if f.hub == nil {
		return
	}

	for _, t := range moved {
		f.hub.Publish(workspaceID, realtime.Event{
			Type:     realtime.TicketUpdated,
			TicketID: t.ID,
			Version:  t.Version,
			ActorID:  actorID,
			At:       t.UpdatedAt.UTC(),
			Ticket:   asBody(t),
		})
		f.publishActivity(workspaceID, actorID, t.Activity)
	}
}

// publishBoard announces a board as the REST body: board.created, board.updated, and
// board.deleted (the board as it was). LAM-85. After the commit, best-effort, as above.
func (f ticketFeed) publishBoard(workspaceID, kind, actorID string, b board.Board) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:      kind,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		ProjectID: b.ProjectID,
		BoardID:   b.ID,
		Board:     asBoardBody(b),
	})
}

// publishEpic, publishSprint, publishMilestone and publishLabel announce a hierarchy
// resource as its REST body: *.created, *.updated, and *.deleted (the resource as it was).
// LAM-93. After the commit, best-effort, as above.
func (f ticketFeed) publishEpic(workspaceID, kind, actorID string, e epic.Epic) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:      kind,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		ProjectID: e.ProjectID,
		EpicID:    e.ID,
		Epic:      asEpicBody(e),
	})
}

func (f ticketFeed) publishSprint(workspaceID, kind, actorID string, s sprint.Sprint) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:      kind,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		ProjectID: s.ProjectID,
		SprintID:  s.ID,
		Sprint:    asSprintBody(s),
	})
}

func (f ticketFeed) publishMilestone(workspaceID, kind, actorID string, m milestone.Milestone) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:        kind,
		ActorID:     actorID,
		At:          time.Now().UTC(),
		ProjectID:   m.ProjectID,
		MilestoneID: m.ID,
		Milestone:   asMilestoneBody(m),
	})
}

func (f ticketFeed) publishLabel(workspaceID, kind, actorID string, l label.Label) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:    kind,
		ActorID: actorID,
		At:      time.Now().UTC(),
		TeamID:  l.TeamID,
		LabelID: l.ID,
		Label:   asLabelBody(l),
	})
}

// publishFolder announces a document folder write: document_folder.created, .updated or
// .deleted, with the folder as the REST body. After the commit, best-effort, as above.
func (f ticketFeed) publishFolder(kind, actorID string, folder document.Folder) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(folder.WorkspaceID, realtime.Event{
		Type:      kind,
		ActorID:   actorID,
		At:        folder.UpdatedAt.UTC(),
		ProjectID: folder.ProjectID,
		FolderID:  folder.ID,
		Folder:    asFolderBody(folder),
	})
}

// publishLink announces a ticket-document link made or removed (LAM-111): ticket.document_linked
// or ticket.document_unlinked, with both ids and no body. Only called when the link actually
// changed, so a repeat of an idempotent request publishes nothing. The workspace is the
// ticket's, found as publish finds it; after the commit, best-effort, as above.
func (f ticketFeed) publishLink(ctx context.Context, kind, actorID, projectID, ticketID, documentID string) {
	if f.hub == nil || f.projects == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), feedTimeout)
	defer cancel()

	workspace, err := f.projects.WorkspaceID(ctx, projectID)
	if err != nil {
		log.Printf("realtime: no workspace for project %s, %s on ticket %s not published: %v",
			projectID, kind, ticketID, err)
		return
	}

	f.hub.Publish(workspace, realtime.Event{
		Type:       kind,
		ActorID:    actorID,
		At:         time.Now().UTC(),
		TicketID:   ticketID,
		DocumentID: documentID,
		ProjectID:  projectID,
	})
}

// publishGitHub announces that a ticket's links on GitHub or their CI changed. No body: the
// ticket itself did not change, and whoever shows this reads GET /tickets/{id}/github.
func (f ticketFeed) publishGitHub(ctx context.Context, actorID string, t ticket.Ticket) {
	if f.hub == nil || f.projects == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), feedTimeout)
	defer cancel()

	workspace, err := f.projects.WorkspaceID(ctx, t.ProjectID)
	if err != nil {
		log.Printf("realtime: no workspace for project %s, %s on ticket %s not published: %v",
			t.ProjectID, realtime.TicketGitHubUpdated, t.ID, err)
		return
	}

	f.hub.Publish(workspace, realtime.Event{
		Type:      realtime.TicketGitHubUpdated,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		TicketID:  t.ID,
		ProjectID: t.ProjectID,
	})
}

// publishDocument announces a document as the REST body: document.created, .updated,
// .archived and .unarchived (LAM-87). The workspace is the document's own. After the
// commit, best-effort, as above.
func (f ticketFeed) publishDocument(kind, actorID string, d document.Document) {
	if f.hub == nil {
		return
	}

	e := realtime.Event{
		Type:       kind,
		Version:    d.Version,
		ActorID:    actorID,
		At:         d.UpdatedAt.UTC(),
		DocumentID: d.ID,
		Document:   asDocumentBody(d),
	}
	if d.ProjectID != nil {
		e.ProjectID = *d.ProjectID
	}
	if d.TeamID != nil {
		e.TeamID = *d.TeamID
	}

	f.hub.Publish(d.WorkspaceID, e)
	f.publishActivity(d.WorkspaceID, actorID, d.Activity)
}

// publishColumn announces a column write as board.column.updated: the column and the
// whole board it is on, so a client can apply either.
func (f ticketFeed) publishColumn(workspaceID, actorID string, res board.Result) {
	if f.hub == nil {
		return
	}

	f.hub.Publish(workspaceID, realtime.Event{
		Type:      realtime.BoardColumnUpdated,
		ActorID:   actorID,
		At:        time.Now().UTC(),
		ProjectID: res.Board.ProjectID,
		BoardID:   res.Board.ID,
		Board:     asBoardBody(res.Board),
		ColumnID:  res.Column.ID,
		Column:    asColumnBody(res.Column),
	})
}
