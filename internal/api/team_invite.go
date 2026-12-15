/*
╔═ team_invite.go ══════════════════════════════════════════════════════════════════════
║  http handlers · team invite codes: read, replace, join
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      CodeNotTeamAdmin          const
║      CodeInviteCodeNotFound    const
║      CodeInviteCodeThrottled   const
║      joinThrottle              struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  GET  /api/v1/teams/{id}/invite-code
║                     POST /api/v1/teams/{id}/invite-code/replace
║                     POST /api/v1/teams/join
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"

	"github.com/danielgtaylor/huma/v2"
)

// ADR 0009. The three refusals the invite routes add.
const (
	// CodeNotTeamAdmin: a member of the team asked for, or to replace, its invite code. Only
	// an owner or admin may. A caller who is not in the team gets team_not_found instead.
	CodeNotTeamAdmin = "not_team_admin"
	// CodeInviteCodeNotFound: a join whose code opens no team - malformed, replaced or never
	// issued, one answer for all three.
	CodeInviteCodeNotFound = "invite_code_not_found"
	// CodeInviteCodeThrottled: too many wrong codes from this account lately. Retry-After
	// says when the next try is accepted.
	CodeInviteCodeThrottled = "invite_code_throttled"
)

// Wrong guesses allowed per account per window. A code is about 49.5 bits; at 10 guesses
// per 10 minutes an account would need longer than the universe has existed to find one.
const (
	joinGuessLimit  = 10
	joinGuessWindow = 10 * time.Minute
)

/*
┏━ joinThrottle ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  wrong invite codes per account, in memory
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      misses    map[account][]time.Time    the window's failures, oldest first
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      registerTeamInvites    one per process
*/

// In memory, per process, like the change feed (ADR 0005: one process). A restart forgets
// the count, which costs an attacker a restart's worth of guesses - nothing near enough to
// matter. Only failures count: joining, or joining a team you are already in, does not.
type joinThrottle struct {
	mu     sync.Mutex
	now    func() time.Time
	misses map[string][]time.Time
}

func newJoinThrottle() *joinThrottle {
	return &joinThrottle{now: time.Now, misses: map[string][]time.Time{}}
}

// wait is how long the account must wait before its next try; zero means go ahead.
func (j *joinThrottle) wait(accountID string) time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()

	recent := j.prune(accountID)
	if len(recent) < joinGuessLimit {
		return 0
	}

	return recent[0].Add(joinGuessWindow).Sub(j.now())
}

// miss records one wrong code.
func (j *joinThrottle) miss(accountID string) {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.misses[accountID] = append(j.prune(accountID), j.now())
}

// prune drops failures older than the window, and the account's entry when none are left,
// so the map holds only accounts that failed in the last ten minutes. Caller holds mu.
func (j *joinThrottle) prune(accountID string) []time.Time {
	cutoff := j.now().Add(-joinGuessWindow)
	recent := j.misses[accountID]
	for len(recent) > 0 && !recent[0].After(cutoff) {
		recent = recent[1:]
	}
	if len(recent) == 0 {
		delete(j.misses, accountID)
		return nil
	}
	j.misses[accountID] = recent

	return recent
}

type inviteCodeBody struct {
	TeamID string `json:"team_id" format:"uuid"`
	Code   string `json:"code" doc:"The team's current invite code, grouped for reading: ABCDE-FGHJK. Ten characters from 23456789ABCDEFGHJKMNPQRSTUVWXYZ (no 0, O, 1, I or L). Give it to a person; they enter it at POST /teams/join."`
}

type inviteCodeOutput struct {
	Body inviteCodeBody
}

type joinTeamInput struct {
	Body struct {
		Code string `json:"code" required:"true" maxLength:"64" doc:"The invite code as the person typed it. Any case; spaces and dashes are ignored."`
	}
}

// inviteError maps the team package's answers onto the codes above.
func inviteError(err error) error {
	switch {
	case errors.Is(err, team.ErrNotFound):
		return NewError(http.StatusNotFound, CodeTeamNotFound, "no such team")
	case errors.Is(err, team.ErrNotTeamAdmin):
		return NewError(http.StatusForbidden, CodeNotTeamAdmin,
			"only an owner or admin of the team may see or replace its invite code")
	case errors.Is(err, team.ErrInviteCodeNotFound):
		return NewError(http.StatusNotFound, CodeInviteCodeNotFound, "no team has that invite code")
	}

	return err
}

/*
┌─ api ───────────────────────────────────────────
│  registers the invite code routes
├─ in ────────────────────────────────────────────
│      api      huma.API
│      svc      *team.Service      nil only for cmd/openapi
│      feed     ticketFeed         tells the joiner's own sockets
├─ example ───────────────────────────────────────
│      →  POST /api/v1/teams/join
*/

// All three are session-only: a token caller gets 403 insufficient_scope. A code grants a
// team, so reading or replacing one is handing out access, and joining is a person choosing
// to be in a team - none of which plainly fits team:read or team:write, which act within
// the teams a token's owner is already in. There are no MCP tools for them either.
//
// The code is never logged: none of these handlers logs, and the error paths return codes
// that do not echo it (docs/api-errors.md: body values are never sent back).
func registerTeamInvites(api huma.API, svc *team.Service, feed ticketFeed) {
	sessionOnly := map[string]any{RequireAuth: true, RequireSession: true}
	throttle := newJoinThrottle()

	huma.Register(api, huma.Operation{
		OperationID: "get-team-invite-code",
		Method:      http.MethodGet,
		Path:        V1 + "/teams/{id}/invite-code",
		Summary:     "Read a team's invite code",
		Description: "Session only. For an owner or admin of the team (`my_role` on the team body says which you are). " +
			"The first read makes the code; later reads return the same one until it is replaced. 403 `not_team_admin` " +
			"for a member who is neither; 404 `team_not_found` for someone not in the team.",
		Metadata: sessionOnly,
	}, func(ctx context.Context, in *teamInput) (*inviteCodeOutput, error) {
		me, _ := auth.FromContext(ctx)

		code, err := svc.InviteCode(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, inviteError(err)
		}

		return &inviteCodeOutput{Body: inviteCodeBody{TeamID: in.ID, Code: team.FormatInviteCode(code)}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "replace-team-invite-code",
		Method:      http.MethodPost,
		Path:        V1 + "/teams/{id}/invite-code/replace",
		Summary:     "Replace a team's invite code",
		Description: "Session only, owner or admin, refused as `get-team-invite-code` is. The old code stops working at once; " +
			"the response carries the new one. Nobody already in the team is removed.",
		Metadata: sessionOnly,
	}, func(ctx context.Context, in *teamInput) (*inviteCodeOutput, error) {
		me, _ := auth.FromContext(ctx)

		code, err := svc.ReplaceInviteCode(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, inviteError(err)
		}

		return &inviteCodeOutput{Body: inviteCodeBody{TeamID: in.ID, Code: team.FormatInviteCode(code)}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "join-team",
		Method:      http.MethodPost,
		Path:        V1 + "/teams/join",
		Summary:     "Join a team with its invite code",
		Description: "Session only. Makes you a `member` of the team the code belongs to and answers with the team " +
			"(`my_role` set). Already in the team: 200 with the team, your role unchanged. A code that opens no team - " +
			"mistyped, replaced, never issued - is 404 `invite_code_not_found`, one answer for all. After 10 wrong codes " +
			"in 10 minutes an account gets 429 `invite_code_throttled` with `Retry-After` (seconds) until the oldest " +
			"of them is 10 minutes old. A join that made you a member also sends `team.joined` to your own open " +
			"sockets, telling every client of yours to list again.",
		Metadata: sessionOnly,
	}, func(ctx context.Context, in *joinTeamInput) (*teamOutput, error) {
		me, _ := auth.FromContext(ctx)

		if wait := throttle.wait(me.AccountID); wait > 0 {
			secs := int(math.Ceil(wait.Seconds()))
			return nil, huma.ErrorWithHeaders(
				NewError(http.StatusTooManyRequests, CodeInviteCodeThrottled,
					"too many wrong invite codes; try again later"),
				http.Header{"Retry-After": []string{strconv.Itoa(secs)}})
		}

		t, joined, err := svc.Join(ctx, me.AccountID, in.Body.Code)
		if errors.Is(err, team.ErrInviteCodeNotFound) {
			throttle.miss(me.AccountID)
		}
		if err != nil {
			return nil, inviteError(err)
		}

		if joined {
			feed.publishJoined(me.AccountID, t)
		}

		return &teamOutput{Body: asTeamBody(t)}, nil
	})
}

// publishJoined tells the account's own connections, on every device, that it can now see
// a team it could not before: team.joined, with the team. PublishTo, not Publish - it is
// this account's news, and the team's other members learn nothing from it.
func (f ticketFeed) publishJoined(accountID string, t team.Team) {
	if f.hub == nil {
		return
	}

	f.hub.PublishTo(t.WorkspaceID, accountID, realtime.Event{
		Type:    realtime.TeamJoined,
		ActorID: accountID,
		At:      time.Now().UTC(),
		TeamID:  t.ID,
		Team:    asTeamBody(t),
	})
}
