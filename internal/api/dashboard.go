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
	"slices"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/dashboard"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"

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
		Skipped   []int         `json:"skipped" nullable:"false" doc:"The index in changes of each one that was not made, because what it names is gone, out of your reach or already there, it does not fit, or it is not valid."`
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
// best-effort, as every publish is. actorID is not the owner when someone deleted a project
// that was on it.
func (f ticketFeed) publishDashboard(ctx context.Context, accounts *account.Service, actorID, accountID string, d dashboard.Dashboard) {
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
		ActorID:   actorID,
		At:        d.UpdatedAt.UTC(),
		Dashboard: asDashboardBody(d),
	})
}

/*
┌─ api ───────────────────────────────────────────
│  registers the dashboard operations
├─ in ────────────────────────────────────────────
│      api         huma.API
│      d           *mcpDeps    the services the MCP dashboard tools check ids with, so both
│                              ways in agree; they are nil only for cmd/openapi
├─ example ───────────────────────────────────────
│      →  GET /api/v1/dashboard
*/

func registerDashboard(api huma.API, d *mcpDeps) {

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

		dash, err := d.dashboards.Get(ctx, me.AccountID)
		if err != nil {
			return nil, dashboardError(err)
		}

		return &dashboardOutput{Body: asDashboardBody(dash)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "change-dashboard",
		Method:      http.MethodPost,
		Path:        V1 + "/dashboard/changes",
		Summary:     "Change your dashboard",
		Description: "A list of small changes rather than a whole layout, so two devices (or a person and an agent) changing it at once keep both changes. " +
			"A change that no longer applies is skipped and listed in `skipped`, which makes sending the same changes again safe. " +
			"So is one naming a project, status, milestone or pinned thing you cannot read, or a status or milestone that is not the project's; " +
			"an add_project with such a piece is skipped whole. " +
			"Announced as `dashboard.updated`, to this account's connections only.",
		Metadata: needs(auth.TicketWrite),
	}, func(ctx context.Context, in *changeDashboardInput) (*changeDashboardOutput, error) {
		me, _ := auth.FromContext(ctx)

		sent, skipped, err := d.readableChanges(ctx, me, in.Body.Changes)
		if err != nil {
			return nil, err
		}

		changes := make([]dashboard.Change, len(sent))
		for i, at := range sent {
			changes[i] = in.Body.Changes[at]
		}
		res, err := d.dashboards.Apply(ctx, me.AccountID, changes, false)
		if err != nil {
			return nil, dashboardError(err)
		}
		for _, i := range res.Skipped {
			skipped = append(skipped, sent[i])
		}
		slices.Sort(skipped)
		if res.Changed {
			d.feed.publishDashboard(ctx, d.accounts, me.AccountID, me.AccountID, res.Dashboard)
		}

		out := &changeDashboardOutput{}
		out.Body.Dashboard = asDashboardBody(res.Dashboard)
		out.Body.Skipped = append([]int{}, skipped...)

		return out, nil
	})
}

// readableChanges splits changes, by index, into those to make and those to skip because
// they name something the caller cannot read. A failed lookup is an error rather than a skip:
// the app would take a skip as the answer and drop the change.
//
// The changes are followed as they go, since a set_piece does not say which project it is
// about and may follow the add_piece it changes. This is done before Apply and not inside it,
// where each lookup would wait for a second connection while holding the first.
func (d *mcpDeps) readableChanges(ctx context.Context, me auth.Identity, changes []dashboard.Change) (send, skip []int, err error) {
	dash, err := d.dashboards.Get(ctx, me.AccountID)
	if err != nil {
		return nil, nil, dashboardError(err)
	}

	boxes := dash.Boxes
	for i, c := range changes {
		ok, err := d.canReadChange(ctx, me, boxes, c)
		if err != nil && !gone(err) {
			return nil, nil, err
		}
		if !ok {
			skip = append(skip, i)

			continue
		}
		send = append(send, i)
		boxes = dashboard.After(boxes, c)
	}

	return send, skip, nil
}

// canReadChange is whether the caller can read everything c puts on the dashboard. The 404 of
// something gone or out of reach comes back as the error. What is wrong in c itself is left to
// Apply, which skips it.
func (d *mcpDeps) canReadChange(ctx context.Context, me auth.Identity, boxes []dashboard.Box, c dashboard.Change) (bool, error) {
	projectID, pieces := strings.ToLower(c.ProjectID), c.Pieces

	switch c.Do {
	case dashboard.AddProject:
		if len(pieces) > dashboard.Capacity {
			return true, nil // never fits, so there is no need to look any of it up
		}
	case dashboard.AddPiece, dashboard.SetPiece:
		if c.Piece == nil {
			return true, nil
		}
		pieces = []dashboard.Piece{*c.Piece}
	default:
		return true, nil
	}

	if c.Do == dashboard.SetPiece {
		box, _, ok := dashboard.Find(boxes, c.Piece.ID)
		if !ok {
			return false, nil
		}
		projectID = box.ProjectID
	} else {
		if !dashboard.IsID(projectID) {
			return true, nil
		}
		if _, err := d.projects.Get(ctx, me.AccountID, projectID); err != nil {
			return false, projectError(err)
		}
	}

	for _, p := range pieces {
		if ok, err := d.canReadPiece(ctx, me, projectID, p); !ok || err != nil {
			return false, err
		}
	}

	return true, nil
}

// canReadPiece holds a piece to what save_dashboard_piece does (fillPiece): a status of the
// project's team, a milestone of the project, and a pin the caller can open.
func (d *mcpDeps) canReadPiece(ctx context.Context, me auth.Identity, projectID string, p dashboard.Piece) (bool, error) {
	switch p.Kind {
	case dashboard.Count, dashboard.List:
		id := strings.ToLower(strOrEmpty(p.StatusID))
		if !dashboard.IsID(id) {
			return true, nil
		}
		statuses, err := d.statusesOf(ctx, me, projectID)

		return slices.ContainsFunc(statuses, func(st team.Status) bool { return st.ID == id }), err

	case dashboard.Milestone, dashboard.Progress:
		id := strOrEmpty(p.MilestoneID)
		if !dashboard.IsID(id) {
			return true, nil
		}
		m, err := d.milestones.Get(ctx, me.AccountID, id)
		if err != nil {
			return false, milestoneError(err)
		}

		return m.ProjectID == projectID, nil

	case dashboard.PinKind:
		if p.Pin == nil || p.Pin.Type == dashboard.PinLink || !dashboard.IsID(p.Pin.ID) {
			return true, nil
		}
		_, err := d.pinTitle(ctx, me, *p.Pin)

		return err == nil, err
	}

	return true, nil
}
