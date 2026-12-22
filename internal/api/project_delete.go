/*
╔═ project_delete.go ═══════════════════════════════════════════════════════════════════
║  http handler · deleting a project
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      registerProjectDelete    func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  DELETE /api/v1/projects/{id}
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

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
)

// Its own file because it is the one project operation that reaches across packages: the
// documents, the uploaded files and the dashboards each belong to a service of their own.
func registerProjectDelete(api huma.API, svc *project.Service, documents *document.Service, files *attachment.Service, dashboards *dashboard.Service, accounts *account.Service, feed ticketFeed) {

	huma.Register(api, huma.Operation{
		OperationID: "delete-project",
		Method:      http.MethodDelete,
		Path:        V1 + "/projects/{id}",
		Summary:     "Delete a project and its tickets, for good",
		Description: "Its tickets (archived ones too, with their comments, files and history), epics, sprints, milestones, boards, document " +
			"folders and saved views (everyone's, shared or private; team-wide views stay) go with it, and nothing but a backup brings them back. " +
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
}
