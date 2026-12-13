/*
╔═ dashboard.go ════════════════════════════════════════════════════════════════════════
║  http handlers · the caller's dashboard
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      CodeDashboard…    const
║      WithDashboards    func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  GET /api/v1/dashboard · POST /api/v1/dashboard/changes
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/dashboard"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"

	"github.com/danielgtaylor/huma/v2"
)

// Only the MCP tools answer these: POST /dashboard/changes skips a change that no longer
// applies instead of refusing it.
const (
	// CodeDashboardProjectNotFound is a project that is not on the dashboard.
	CodeDashboardProjectNotFound = "dashboard_project_not_found"
	// CodeDashboardPieceNotFound is a piece that is not on the dashboard.
	CodeDashboardPieceNotFound = "dashboard_piece_not_found"
	// CodeDashboardFull is a piece that does not fit in what is left of its project's box,
	// or one project more than a dashboard holds.
	CodeDashboardFull = "dashboard_full"
	// CodeDashboardVersionNotFound is an undo with nothing to go back to, or to a version
	// no longer kept.
	CodeDashboardVersionNotFound = "dashboard_version_not_found"
)

// WithDashboards supplies the dashboard service.
func WithDashboards(svc *dashboard.Service) APIOption {
	return func(o *apiOptions) { o.dashboards = svc }
}

type dashboardBody struct {
	Version   int             `json:"version" doc:"Rises by one with every change. 0 until the first."`
	Projects  []dashboard.Box `json:"projects" nullable:"false" doc:"One box per project, in the order they are shown."`
	UpdatedAt *time.Time      `json:"updated_at" doc:"Null until the first change."`
}

type dashboardOutput struct {
	Body dashboardBody
}

type changeDashboardInput struct {
	Body struct {
		Changes []dashboard.Change `json:"changes" required:"true" minItems:"1" maxItems:"200" nullable:"false" doc:"Made in order, all in one transaction."`
	}
}

type changeDashboardOutput struct {
	Body struct {
		Dashboard dashboardBody `json:"dashboard"`
		Skipped   []int         `json:"skipped" nullable:"false" doc:"The index in changes of each one that was not made, because what it names is gone or already there, it does not fit, or it is not valid."`
	}
}

func asDashboardBody(d dashboard.Dashboard) dashboardBody {
	b := dashboardBody{Version: d.Version, Projects: d.Boxes}
	if b.Projects == nil {
		b.Projects = []dashboard.Box{}
	}
	if d.Version > 0 {
		at := d.UpdatedAt.UTC()
		b.UpdatedAt = &at
	}

	return b
}

func dashboardError(err error) error {
	var bad *dashboard.Invalid

	switch {
	case errors.As(err, &bad):
		return newFieldError(defaultCode(http.StatusUnprocessableEntity), bad.Field+" "+bad.Reason, bad.Field, bad.Reason)
	case errors.Is(err, dashboard.ErrBoxNotFound):
		return NewError(http.StatusNotFound, CodeDashboardProjectNotFound, "that project is not on the dashboard")
	case errors.Is(err, dashboard.ErrPieceNotFound):
		return NewError(http.StatusNotFound, CodeDashboardPieceNotFound, "no such piece on the dashboard")
	case errors.Is(err, dashboard.ErrBoxFull):
		return NewError(http.StatusUnprocessableEntity, CodeDashboardFull,
			"the piece does not fit: a box has 8 cells, and count and pin take 1, milestone and progress 2, list 4. Remove a piece first.")
	case errors.Is(err, dashboard.ErrTooManyBoxes):
		return NewError(http.StatusUnprocessableEntity, CodeDashboardFull, "the dashboard has as many projects as it can hold")
	case errors.Is(err, dashboard.ErrVersionNotFound):
		return NewError(http.StatusNotFound, CodeDashboardVersionNotFound, "there is no such version to go back to")
	}

	return err
}

// publishDashboard announces a changed dashboard to its owner's own connections: the other
// devices, and the app when it was an agent that made the change. After the commit,
// best-effort, as every publish is.
func (f ticketFeed) publishDashboard(ctx context.Context, accounts *account.Service, accountID string, d dashboard.Dashboard) {
	if f.hub == nil || accounts == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), feedTimeout)
	defer cancel()

	profile, err := accounts.Profile(ctx, accountID)
	if err != nil || profile.WorkspaceID == "" {
		log.Printf("realtime: no workspace for account %s, dashboard.updated not published: %v", accountID, err)

		return
	}

	f.hub.PublishTo(profile.WorkspaceID, accountID, realtime.Event{
		Type:      realtime.DashboardUpdated,
		Version:   d.Version,
		ActorID:   accountID,
		At:        d.UpdatedAt.UTC(),
		Dashboard: asDashboardBody(d),
	})
}

/*
┌─ api ───────────────────────────────────────────
│  registers the dashboard operations
├─ in ────────────────────────────────────────────
│      api         huma.API
│      svc         *dashboard.Service    nil only for cmd/openapi
│      accounts    *account.Service      names the caller's workspace, to publish
│      feed        ticketFeed            publishes each committed write
├─ example ───────────────────────────────────────
│      →  GET /api/v1/dashboard
*/

func registerDashboard(api huma.API, svc *dashboard.Service, accounts *account.Service, feed ticketFeed) {

	huma.Register(api, huma.Operation{
		OperationID: "get-dashboard",
		Method:      http.MethodGet,
		Path:        V1 + "/dashboard",
		Summary:     "Fetch your dashboard",
		Description: "Each account has one, seen by nobody else. Empty at version 0 until it is first changed. It holds choices, not numbers: " +
			"what a piece says is read from the tickets.",
		Metadata: needs(auth.TicketRead),
	}, func(ctx context.Context, _ *struct{}) (*dashboardOutput, error) {
		me, _ := auth.FromContext(ctx)

		d, err := svc.Get(ctx, me.AccountID)
		if err != nil {
			return nil, dashboardError(err)
		}

		return &dashboardOutput{Body: asDashboardBody(d)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "change-dashboard",
		Method:      http.MethodPost,
		Path:        V1 + "/dashboard/changes",
		Summary:     "Change your dashboard",
		Description: "A list of small changes rather than a whole layout, so two devices (or a person and an agent) changing it at once keep both changes. " +
			"A change that no longer applies is skipped and listed in `skipped`, which makes sending the same changes again safe. " +
			"Announced as `dashboard.updated`, to this account's connections only.",
		Metadata: needs(auth.TicketWrite),
	}, func(ctx context.Context, in *changeDashboardInput) (*changeDashboardOutput, error) {
		me, _ := auth.FromContext(ctx)

		res, err := svc.Apply(ctx, me.AccountID, in.Body.Changes, false)
		if err != nil {
			return nil, dashboardError(err)
		}
		if res.Changed {
			feed.publishDashboard(ctx, accounts, me.AccountID, res.Dashboard)
		}

		out := &changeDashboardOutput{}
		out.Body.Dashboard = asDashboardBody(res.Dashboard)
		out.Body.Skipped = append([]int{}, res.Skipped...)

		return out, nil
	})
}
