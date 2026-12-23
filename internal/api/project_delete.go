/*
╔═ project_delete.go ═══════════════════════════════════════════════════════════════════
║  http handler · deleting a project
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      registerProjectDelete    func
║      deletePreviewBody        struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  DELETE /api/v1/projects/{id} · GET /api/v1/projects/{id}/delete-preview
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"net/http"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/attachment"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/dashboard"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/project"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
)

type ticketCounts struct {
	Open     int `json:"open" minimum:"0" doc:"Live tickets: the ones every list shows."`
	Archived int `json:"archived" minimum:"0" doc:"Archived tickets, which no list shows but a delete takes all the same."`
}

type deletePreviewBody struct {
	Tickets          ticketCounts `json:"tickets" doc:"The project's tickets, live and archived. A delete takes both, with their comments, files and history."`
	Epics            int          `json:"epics" minimum:"0" doc:"Epics a delete takes, archived ones included."`
	Sprints          int          `json:"sprints" minimum:"0" doc:"Sprints a delete takes."`
	Milestones       int          `json:"milestones" minimum:"0" doc:"Milestones a delete takes, archived ones included."`
	Boards           int          `json:"boards" minimum:"0" doc:"Boards a delete takes."`
	Folders          int          `json:"folders" minimum:"0" doc:"Document folders a delete takes."`
	SavedViews       int          `json:"saved_views" minimum:"0" doc:"Saved views a delete takes, everyone's, shared or private: the project's own, and team-wide views of one of its boards. Other team-wide views are not counted, as they stay."`
	SavedViewsOthers int          `json:"saved_views_others" minimum:"0" doc:"Of saved_views, the ones the caller does not own (a team's own view, which has no owner, among them)."`
	DocumentsKept    int          `json:"documents_kept" minimum:"0" doc:"Documents a delete keeps, archived ones included: they move to the project's team."`
}

type deletePreviewOutput struct {
	Body deletePreviewBody
}

// Its own file because it is the one project operation that reaches across packages: the
// documents, the uploaded files and the dashboards each belong to a service of their own.
func registerProjectDelete(api huma.API, svc *project.Service, tickets *ticket.Service, documents *document.Service, files *attachment.Service, dashboards *dashboard.Service, accounts *account.Service, feed ticketFeed) {

	huma.Register(api, huma.Operation{
		OperationID: "delete-project",
		Method:      http.MethodDelete,
		Path:        V1 + "/projects/{id}",
		Summary:     "Delete a project and its tickets, for good",
		Description: "Its tickets (archived ones too, with their comments, files and history), epics, sprints, milestones, boards, document " +
			"folders and saved views (everyone's, shared or private, team-wide views of its boards among them; other team-wide views stay) go with it, and nothing but a backup brings them back. " +
			"Its documents are kept: they move to the project's team. " +
			"Its box, with its pieces, is taken off every dashboard that has one. " +
			"Each document moved is announced as `document.updated`, then the project as `project.deleted`, " +
			"then each changed dashboard to its owner as `dashboard.updated`.",
		Metadata: needs(auth.ProjectWrite),
	}, func(ctx context.Context, in *projectInput) (*struct{}, error) {
		me, _ := auth.FromContext(ctx)

		var (
			moved     []document.Document
			keys      []string
			workspace string
			changed   map[string]dashboard.Dashboard
		)
		p, err := svc.Delete(ctx, me.AccountID, in.ID, func(ctx context.Context, tx pgx.Tx, p project.Project) (err error) {
			if workspace, err = svc.WorkspaceID(ctx, p.ID); err != nil {
				return err
			}
			if moved, err = documents.ReleaseProject(ctx, tx, p.ID, p.TeamID); err != nil {
				return err
			}
			if files != nil {
				if keys, err = files.ProjectKeys(ctx, tx, p.ID); err != nil {
					return err
				}
			}
			changed, err = dashboards.DropProject(ctx, tx, p.ID)

			return err
		})
		if err != nil {
			return nil, projectError(err)
		}

		if files != nil {
			files.Discard(keys)
		}
		for _, d := range moved {
			feed.publishDocument(realtime.DocumentUpdated, me.AccountID, d)
		}
		feed.publishProjectAs(realtime.ProjectDeleted, workspace, me.AccountID, p)
		for owner, d := range changed {
			feed.publishDashboard(ctx, accounts, me.AccountID, owner, d)
		}

		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-project-delete-preview",
		Method:      http.MethodGet,
		Path:        V1 + "/projects/{id}/delete-preview",
		Summary:     "Count what deleting a project would take, without deleting it",
		Description: "Read-only: the counts `DELETE /projects/{id}` would remove, and the documents it would keep. " +
			"Archived tickets are counted apart from live ones, as no list reports them: a client asks for this before a delete, " +
			"so a project whose tickets are all archived is not taken for an empty one. " +
			"Anyone who may read the project may read this; 404 as for `GET /projects/{id}`.",
		Metadata: needs(auth.ProjectRead),
	}, func(ctx context.Context, in *projectInput) (*deletePreviewOutput, error) {
		me, _ := auth.FromContext(ctx)

		// The project first: it is what says the caller may see any of this, and 404s if not.
		d, err := svc.DeletePreview(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, projectError(err)
		}
		open, archived, err := tickets.Census(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, err
		}
		docs, folders, err := documents.ProjectCensus(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, err
		}

		return &deletePreviewOutput{Body: deletePreviewBody{
			Tickets:          ticketCounts{Open: open, Archived: archived},
			Epics:            d.Epics,
			Sprints:          d.Sprints,
			Milestones:       d.Milestones,
			Boards:           d.Boards,
			Folders:          folders,
			SavedViews:       d.SavedViews,
			SavedViewsOthers: d.SavedViewsOthers,
			DocumentsKept:    docs,
		}}, nil
	})
}
