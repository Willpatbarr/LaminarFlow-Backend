/*
╔═ github.go ═══════════════════════════════════════════════════════════════════════════
║  http handlers · what GitHub activity does to a team's tickets
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      CodeGitHubRulesConflict    const
║      CodeGitHubRuleInvalid      const
║      NewGitHubAnnouncer         func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  GET · PUT /api/v1/teams/{id}/github-rules
║                     GET /api/v1/teams/{id}/github-log
║      main        →  the poller's announcer
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/github"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/project"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// CodeGitHubRulesConflict is a 409: the rules were saved since the version sent.
	CodeGitHubRulesConflict = "github_rules_conflict"

	// CodeGitHubRuleInvalid is a 422 at body.rules[i].<member>.
	CodeGitHubRuleInvalid = "github_rule_invalid"
)

// WithGitHub enables the GitHub handlers.
func WithGitHub(svc *github.Service) APIOption {
	return func(o *apiOptions) { o.github = svc }
}

type githubRuleBody struct {
	Trigger       string   `json:"trigger" required:"true" maxLength:"50" doc:"What happened: the name of one of triggers. An unknown one is a 422 github_rule_invalid."`
	From          string   `json:"from" required:"true" enum:"any,earlier,listed" doc:"Where the ticket must be. any: wherever it is, which can move it backwards. earlier: in a status before the target in the team's order, or in none. listed: in one of from_status_ids."`
	FromStatusIDs []string `json:"from_status_ids" required:"true" nullable:"false" maxItems:"200" format:"uuid" doc:"For from=listed, the statuses; ignored and stored empty otherwise."`
	ClosingOnly   bool     `json:"closing_only" required:"true" doc:"Only when the text says it finishes the ticket: fix, close or resolve (any form) and then the id, as in \"Fixes LBE-84\"."`
	Repo          string   `json:"repo" required:"true" maxLength:"200" doc:"Only in this repository, as owner/name. Empty for any."`
	ToStatusID    *string  `json:"to_status_id" required:"true" nullable:"true" format:"uuid" doc:"The status the ticket moves to. Null once that status has been deleted: the rule then does nothing until another is chosen."`
	Enabled       bool     `json:"enabled" required:"true"`
}

// githubRuleOut is githubRuleBody and what the server adds. Written out, not embedded: huma
// leaves the members of an unexported embedded struct out of the schema.
type githubRuleOut struct {
	Trigger       string   `json:"trigger" required:"true" maxLength:"50" doc:"What happened: the name of one of triggers. An unknown one is a 422 github_rule_invalid."`
	From          string   `json:"from" required:"true" enum:"any,earlier,listed" doc:"Where the ticket must be. any: wherever it is, which can move it backwards. earlier: in a status before the target in the team's order, or in none. listed: in one of from_status_ids."`
	FromStatusIDs []string `json:"from_status_ids" required:"true" nullable:"false" maxItems:"200" format:"uuid" doc:"For from=listed, the statuses; ignored and stored empty otherwise."`
	ClosingOnly   bool     `json:"closing_only" required:"true" doc:"Only when the text says it finishes the ticket: fix, close or resolve (any form) and then the id, as in \"Fixes LBE-84\"."`
	Repo          string   `json:"repo" required:"true" maxLength:"200" doc:"Only in this repository, as owner/name. Empty for any."`
	ToStatusID    *string  `json:"to_status_id" required:"true" nullable:"true" format:"uuid" doc:"The status the ticket moves to. Null once that status has been deleted: the rule then does nothing until another is chosen."`
	Enabled       bool     `json:"enabled" required:"true"`
	Problem       *string  `json:"problem" nullable:"true" doc:"Why the rule cannot act, for a person: a status it needs was deleted. Null when it can."`
}

type githubTriggerBody struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type githubRulesOutput struct {
	Body struct {
		Mode     string              `json:"mode" enum:"off,test,live" doc:"off: nothing is decided. test: each event is decided and logged, and no ticket moves. live: tickets move."`
		Version  int                 `json:"version" doc:"Send it back with a PUT. 0: never saved, so rules are suggestions made from the team's statuses, in test mode."`
		Rules    []githubRuleOut     `json:"rules" nullable:"false" doc:"In order. The first that fits an event is the one that acts."`
		Triggers []githubTriggerBody `json:"triggers" nullable:"false" doc:"Every trigger a rule may name. More may be added."`
	}
}

type githubTeamInput struct {
	ID string `path:"id" format:"uuid"`
}

type saveGitHubRulesInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Mode    string           `json:"mode" required:"true" enum:"off,test,live"`
		Version int              `json:"version" required:"true" minimum:"0" doc:"The version these rules were edited from."`
		Rules   []githubRuleBody `json:"rules" required:"true" nullable:"false" maxItems:"50" doc:"The whole list. It replaces the one stored."`
	}
}

type githubLogInput struct {
	ID    string `path:"id" format:"uuid"`
	Limit int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
}

type githubLogBody struct {
	ID         string    `json:"id"`
	TicketID   string    `json:"ticket_id"`
	Identifier *string   `json:"identifier" nullable:"true" doc:"The ticket's id as a person says it: LBE-84."`
	Trigger    string    `json:"trigger"`
	Repo       string    `json:"repo"`
	URL        string    `json:"url" doc:"The branch, pull request, commit or CI run on GitHub."`
	Outcome    string    `json:"outcome" enum:"moved,would_move,not_moved" doc:"would_move: the team is in test mode."`
	Reason     *string   `json:"reason" nullable:"true" doc:"Why the ticket was not moved, for a person."`
	FromStatus *string   `json:"from_status" nullable:"true" doc:"The name of the ticket's status at the time."`
	ToStatus   *string   `json:"to_status" nullable:"true" doc:"The name of the status it moved to, or would have."`
	OccurredAt time.Time `json:"occurred_at"`
	HandledAt  time.Time `json:"handled_at"`
}

type githubLogOutput struct {
	Body struct {
		Items []githubLogBody `json:"items" nullable:"false"`
	}
}

func asGitHubRules(a github.Automation) *githubRulesOutput {
	out := &githubRulesOutput{}
	out.Body.Mode, out.Body.Version = a.Mode, a.Version
	out.Body.Rules = make([]githubRuleOut, len(a.Rules))
	for i, r := range a.Rules {
		b := githubRuleOut{Trigger: string(r.Trigger), From: r.From, FromStatusIDs: r.FromIDs,
			ClosingOnly: r.ClosingOnly, Repo: r.Repo, ToStatusID: r.ToID, Enabled: r.Enabled}
		if b.FromStatusIDs == nil {
			b.FromStatusIDs = []string{}
		}
		if p := r.Problem(); p != "" {
			b.Problem = &p
		}
		out.Body.Rules[i] = b
	}
	out.Body.Triggers = make([]githubTriggerBody, len(github.Triggers))
	for i, t := range github.Triggers {
		out.Body.Triggers[i] = githubTriggerBody{Name: string(t.Name), Description: t.Doc}
	}

	return out
}

func githubError(err error) error {
	var bad *github.InvalidRule
	switch {
	case errors.Is(err, github.ErrTeamNotFound):
		return NewError(http.StatusNotFound, CodeTeamNotFound, "no such team")
	case errors.Is(err, github.ErrStale):
		return NewError(http.StatusConflict, CodeGitHubRulesConflict, "the rules were changed since you read them")
	case errors.As(err, &bad):
		return newFieldError(CodeGitHubRuleInvalid, "a rule was not accepted",
			"body.rules["+strconv.Itoa(bad.Index)+"]."+bad.Field, bad.Field+" "+bad.Reason)
	}

	return err
}

/*
┌─ api ───────────────────────────────────────────
│  registers the GitHub operations
├─ in ────────────────────────────────────────────
│      api     huma.API
│      svc     *github.Service    nil only for cmd/openapi and tests of something else
├─ example ───────────────────────────────────────
│      →  GET /api/v1/teams/{id}/github-rules
*/

func registerGitHub(api huma.API, svc *github.Service) {
	huma.Register(api, huma.Operation{
		OperationID: "get-github-rules",
		Method:      http.MethodGet,
		Path:        V1 + "/teams/{id}/github-rules",
		Summary:     "Read what GitHub activity does to a team's tickets",
		Metadata:    needs(auth.TeamRead),
	}, func(ctx context.Context, in *githubTeamInput) (*githubRulesOutput, error) {
		me, _ := auth.FromContext(ctx)
		a, err := svc.Automation(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, githubError(err)
		}

		return asGitHubRules(a), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "save-github-rules",
		Method:      http.MethodPut,
		Path:        V1 + "/teams/{id}/github-rules",
		Summary:     "Replace a team's GitHub rules and switch",
		Description: "Takes the whole list, in order. `version` is the one that was read; if the rules have been saved since, the answer is a 409 " +
			"`github_rules_conflict` and nothing is written. A rule naming an unknown trigger or another team's status is a 422 `github_rule_invalid` " +
			"at `body.rules[i]`. Applies from the next event on: what was already decided is not decided again.",
		Metadata: needs(auth.TeamWrite),
	}, func(ctx context.Context, in *saveGitHubRulesInput) (*githubRulesOutput, error) {
		me, _ := auth.FromContext(ctx)

		a := github.Automation{Mode: in.Body.Mode, Version: in.Body.Version, Rules: make([]github.Rule, len(in.Body.Rules))}
		for i, r := range in.Body.Rules {
			a.Rules[i] = github.Rule{Trigger: github.Trigger(r.Trigger), From: r.From, FromIDs: r.FromStatusIDs,
				ClosingOnly: r.ClosingOnly, Repo: r.Repo, ToID: r.ToStatusID, Enabled: r.Enabled}
		}
		saved, err := svc.Save(ctx, me.AccountID, in.ID, a)
		if err != nil {
			return nil, githubError(err)
		}

		return asGitHubRules(saved), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-github-log",
		Method:      http.MethodGet,
		Path:        V1 + "/teams/{id}/github-log",
		Summary:     "What GitHub activity did, or would have done, to a team's tickets",
		Description: "Newest first. What happened before the repository was followed is not in it.",
		Metadata:    needs(auth.TicketRead),
	}, func(ctx context.Context, in *githubLogInput) (*githubLogOutput, error) {
		me, _ := auth.FromContext(ctx)
		entries, err := svc.Log(ctx, me.AccountID, in.ID, in.Limit)
		if err != nil {
			return nil, githubError(err)
		}

		out := &githubLogOutput{}
		out.Body.Items = make([]githubLogBody, len(entries))
		for i, e := range entries {
			out.Body.Items[i] = githubLogBody{ID: e.ID, TicketID: e.TicketID, Identifier: e.Identifier, Trigger: string(e.Trigger),
				Repo: e.Repo, URL: e.URL, Outcome: e.Outcome, Reason: e.Reason, FromStatus: e.From, ToStatus: e.To,
				OccurredAt: e.OccurredAt.UTC(), HandledAt: e.HandledAt.UTC()}
		}

		return out, nil
	})
}

type githubAnnouncer struct{ feed ticketFeed }

// NewGitHubAnnouncer publishes what the poller changes on the change feed, as the same
// write made through the API would be.
func NewGitHubAnnouncer(pool *pgxpool.Pool, hub *realtime.Hub) github.Announcer {
	return githubAnnouncer{ticketFeed{hub: hub, projects: project.NewService(pool)}}
}

func (a githubAnnouncer) TicketMoved(ctx context.Context, accountID string, t ticket.Ticket, renumbered []ticket.Ticket) {
	for _, o := range renumbered {
		a.feed.publish(ctx, realtime.TicketUpdated, accountID, o)
	}
	a.feed.publish(ctx, realtime.TicketUpdated, accountID, t)
}
