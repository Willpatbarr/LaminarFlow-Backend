/*
╔═ bootstrap.go ════════════════════════════════════════════════════════════════════════
║  http handlers · team and project creation, and their lists
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      CodeTeamNotFound       const
║      CodeTeamNameTaken      const
║      CodeProjectNotFound    const
║      CodeProjectKeyTaken    const
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  POST /api/v1/teams · POST /api/v1/projects
║                     POST /api/v1/teams/list · POST /api/v1/projects/list
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/idempotency"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/project"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"

	"github.com/danielgtaylor/huma/v2"
)

const (
	CodeTeamNotFound    = "team_not_found"
	CodeTeamNameTaken   = "team_name_taken"
	CodeProjectNotFound = "project_not_found"
	CodeProjectKeyTaken = "project_key_taken"
)

// Creation responses carry what was seeded rather than only the new id, so a client can
// render the team or the board without a second round trip - and so that "what did
// bootstrap actually do" is answerable from the response rather than from the source.

type statusBody struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Color    string `json:"color"`
	Position int    `json:"position"`
	Category string `json:"category" doc:"not_started, in_progress or done. Reporting depends on it, and it survives a rename."`
}

type teamBody struct {
	ID          string       `json:"id"`
	WorkspaceID string       `json:"workspace_id"`
	Name        string       `json:"name"`
	Statuses    []statusBody `json:"statuses" doc:"Seeded on creation. Ordinary rows - rename or delete them freely."`
	AspectTypes []string     `json:"aspect_types" doc:"Seeded on creation. Starter types, not system types. Empty on get and list, which do not load them."`
	MyRole      *string      `json:"my_role" nullable:"true" enum:"owner,admin,member" doc:"Your role on this team (ADR 0009): owner or admin may read and replace its invite code (GET /teams/{id}/invite-code), member may not. Every team you can read is one you are in, so it is set on every response. Null in a team.updated event, which goes to every member and so cannot carry one person's role."`
}

type teamOutput struct {
	Body teamBody
}

type createTeamInput struct {
	KeyedInput
	Body struct {
		WorkspaceID string `json:"workspace_id" required:"true" format:"uuid"`
		Name        string `json:"name" required:"true" minLength:"1" maxLength:"100" doc:"1 to 100 characters (not bytes), on one line: no line breaks or control characters, and not only whitespace or invisible characters."`
		Bare        bool   `json:"bare,omitempty" default:"false" doc:"Skip seeding. For an importer restoring a team that already has its own statuses and aspect types. Optional; omitted means false, a fully seeded team."`
	}
}

type teamInput struct {
	ID string `path:"id" format:"uuid"`
}

type projectColumnBody struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"`
	StatusID string `json:"status_id" doc:"The status the column holds: the first, in the team's order, when it holds several, and empty when it holds none."`
}

type projectBody struct {
	ID      string              `json:"id"`
	TeamID  string              `json:"team_id"`
	Name    string              `json:"name"`
	Key     *string             `json:"key" doc:"The letters of the project's ticket ids: 3 to 5 capital letters, unique within the workspace. A ticket of project MMA is MMA-12. Null only for a project created before keys existed and not yet given one."`
	BoardID *string             `json:"board_id" doc:"The project's board: the one seeded on creation, or the oldest it has if that was deleted. Null when it has none - a project with no board is legal. POST /boards/list has them all."`
	Columns []projectColumnBody `json:"columns" doc:"The columns of board_id, in board order; on creation, one per status the team had. Empty when there is no board. GET /boards/{id} has each column whole."`
}

type renameTeamInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Name string `json:"name" required:"true" minLength:"1" maxLength:"100" doc:"1 to 100 characters (not bytes), on one line: no line breaks or control characters, and not only whitespace or invisible characters. A stored name from before the one-line rule may be sent back unchanged. Unique within the workspace."`
	}
}

type renameProjectInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Name string  `json:"name" required:"true" minLength:"1" maxLength:"100" doc:"1 to 100 characters (not bytes), on one line: no line breaks or control characters, and not only whitespace or invisible characters. A stored name from before the one-line rule may be sent back unchanged."`
		Key  *string `json:"key,omitempty" pattern:"^[A-Z]{3,5}$" doc:"A new key: 3 to 5 capital letters, unique within the workspace. Optional; omitted leaves the key as it is. Changing it changes the id of every ticket in the project - MMA-12 becomes MOB-12 - and the numbers stay."`
	}
}

type projectOutput struct {
	Body projectBody
}

type createProjectInput struct {
	KeyedInput
	Body struct {
		TeamID string `json:"team_id" required:"true" format:"uuid"`
		Name   string `json:"name" required:"true" minLength:"1" maxLength:"100" doc:"1 to 100 characters (not bytes), on one line: no line breaks or control characters, and not only whitespace or invisible characters."`
		Bare   bool   `json:"bare,omitempty" default:"false" doc:"Skip the board. A project with no board is legal and renders empty. Optional; omitted means false, a project with its board."`
		Key    string `json:"key,omitempty" pattern:"^[A-Z]{3,5}$" doc:"The letters of the project's ticket ids: 3 to 5 capital letters, unique within the workspace. Optional; omitted means one is chosen from the name - the initials of three or more words, otherwise the first three letters - with a letter added if that is taken."`
	}
}

type projectInput struct {
	ID string `path:"id" format:"uuid"`
}

func asStatusBody(st team.Status) statusBody {
	return statusBody{ID: st.ID, Name: st.Name, Color: st.Color, Position: st.Position, Category: st.Category}
}

func asTeamBody(t team.Team) teamBody {
	out := teamBody{
		ID:          t.ID,
		WorkspaceID: t.WorkspaceID,
		Name:        t.Name,
		Statuses:    make([]statusBody, len(t.Statuses)),
		AspectTypes: t.AspectTypes,
	}
	for i, st := range t.Statuses {
		out.Statuses[i] = asStatusBody(st)
	}
	if out.AspectTypes == nil {
		out.AspectTypes = []string{}
	}
	if t.MyRole != "" {
		role := t.MyRole
		out.MyRole = &role
	}

	return out
}

func asProjectBody(p project.Project) projectBody {
	out := projectBody{
		ID:      p.ID,
		TeamID:  p.TeamID,
		Name:    p.Name,
		Columns: make([]projectColumnBody, len(p.Columns)),
	}
	if p.Key != "" {
		out.Key = &p.Key
	}
	if p.BoardID != "" {
		out.BoardID = &p.BoardID
	}
	for i, c := range p.Columns {
		out.Columns[i] = projectColumnBody{ID: c.ID, Name: c.Name, Position: c.Position, StatusID: c.StatusID}
	}

	return out
}

// teamError separates the two failures a creation can have. A name collision is a 409:
// the request is fine and the current state refuses it, and sending it again under
// another name succeeds - which is exactly the line docs/api-errors.md draws.
func teamError(err error) error {
	if e := limitError(err); e != nil {
		return e
	}

	switch {
	case errors.Is(err, team.ErrNotFound):
		return NewError(http.StatusNotFound, CodeTeamNotFound, "no such workspace")
	case errors.Is(err, team.ErrNameTaken):
		return NewError(http.StatusConflict, CodeTeamNameTaken,
			"a team of that name already exists in this workspace")
	}

	return err
}

func projectError(err error) error {
	if e := limitError(err); e != nil {
		return e
	}

	switch {
	case errors.Is(err, project.ErrNotFound):
		return NewError(http.StatusNotFound, CodeProjectNotFound, "no such team or project")
	case errors.Is(err, project.ErrKeyTaken):
		return NewError(http.StatusConflict, CodeProjectKeyTaken,
			"another project of this workspace already has that key")
	case errors.Is(err, project.ErrKeyInvalid):
		return newFieldError(defaultCode(http.StatusUnprocessableEntity),
			"the key was not accepted", "body.key", "a project key is 3 to 5 capital letters")
	}

	return err
}

/*
┌─ api ───────────────────────────────────────────
│  registers team and project creation
├─ in ────────────────────────────────────────────
│      api        huma.API
│      teamSvc    *team.Service       nil only for cmd/openapi
│      projSvc    *project.Service    nil only for cmd/openapi
├─ example ───────────────────────────────────────
│      →  POST /api/v1/teams
*/

func registerBootstrap(api huma.API, teamSvc *team.Service, projSvc *project.Service, feed ticketFeed, idem *idempotency.Store) {

	huma.Register(api, huma.Operation{
		OperationID: "create-team",
		Method:      http.MethodPost,
		Path:        V1 + "/teams",
		Summary:     "Create a team, with the rows it needs to be usable",
		Description: "Seeds three statuses, five starter aspect types and one shared saved view, in the same " +
			"transaction that creates the team - so a team is never observable half-configured. " +
			"Everything seeded is an ordinary row: rename it, delete it, replace it. Nothing is privileged, " +
			"and no default labels are seeded, because a label vocabulary is a team's own.",
		Metadata: needs(auth.TeamWrite),
	}, func(ctx context.Context, in *createTeamInput) (*createdOutput[teamBody], error) {
		me, _ := auth.FromContext(ctx)

		t, replayed, err := keyed(ctx, idem, me.AccountID, in.key(), "create-team", team.ErrNotFound,
			func(ctx context.Context) (team.Team, string, error) {
				t, err := teamSvc.Create(ctx, me.AccountID, team.CreateParams{
					WorkspaceID: in.Body.WorkspaceID,
					Name:        in.Body.Name,
					Bare:        in.Body.Bare,
				})
				return t, t.ID, err
			},
			func(ctx context.Context, id string) (team.Team, error) { return teamSvc.Get(ctx, me.AccountID, id) })
		if err != nil {
			return nil, teamError(err)
		}

		// A replay wrote nothing, so there is nothing to announce.
		if !replayed {
			feed.publishTeam(t.WorkspaceID, me.AccountID, t)
		}

		return created(in.key(), replayed, asTeamBody(t)), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-team",
		Method:      http.MethodGet,
		Path:        V1 + "/teams/{id}",
		Summary:     "Fetch one team with its statuses",
		Metadata:    needs(auth.TeamRead),
	}, func(ctx context.Context, in *teamInput) (*teamOutput, error) {
		me, _ := auth.FromContext(ctx)

		t, err := teamSvc.Get(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, teamError(err)
		}

		return &teamOutput{Body: asTeamBody(t)}, nil
	})

	// The team list is where a client learns statuses: they ride on each team, with
	// category and position, so one call fills the store and a second is never needed.
	// Three statuses a team keeps the payload small; if that stops being true, the
	// answer is POST /statuses/list beside this, not a heavier team.
	huma.Register(api, huma.Operation{
		OperationID: "update-team",
		Method:      http.MethodPut,
		Path:        V1 + "/teams/{id}",
		Summary:     "Rename a team",
		Description: "Last write wins: a team has no version, so there is no `If-Match`. 409 `team_name_taken` when " +
			"another team of the workspace has the name. Announced as `team.updated`.",
		Metadata: needs(auth.TeamWrite),
	}, func(ctx context.Context, in *renameTeamInput) (*teamOutput, error) {
		me, _ := auth.FromContext(ctx)

		t, err := teamSvc.Rename(ctx, me.AccountID, in.ID, in.Body.Name)
		if err != nil {
			return nil, teamError(err)
		}

		feed.publishTeam(t.WorkspaceID, me.AccountID, t)

		return &teamOutput{Body: asTeamBody(t)}, nil
	})

	registerList(api, listSpec[teamBody]{
		OperationID: "list-teams",
		Permission:  auth.TeamRead,
		Path:        V1 + "/teams/list",
		Summary:     "List the teams you are a member of, each with its statuses and your role (a read - see the description for why it is a POST)",
		Fields:      team.Fields,
		Run: func(ctx context.Context, accountID string, req listRequest) (listPage[teamBody], error) {
			p := team.ListParams{Sort: req.Sort, Limit: req.Limit, Cursor: req.Cursor}
			if req.Filter != nil {
				p.Filter = *req.Filter
			}

			page, err := teamSvc.List(ctx, accountID, p)
			if err != nil {
				return listPage[teamBody]{}, err
			}

			items := make([]teamBody, len(page.Teams))
			for i, t := range page.Teams {
				items[i] = asTeamBody(t)
			}

			return listPage[teamBody]{Items: items, NextCursor: page.NextCursor, HasMore: page.HasMore}, nil
		},
	})

	huma.Register(api, huma.Operation{
		OperationID: "create-project",
		Method:      http.MethodPost,
		Path:        V1 + "/projects",
		Summary:     "Create a project, with the board it renders with",
		Description: "Seeds one board with a column per status the team has, each mapped to that status. " +
			"This is the second bootstrap point: board is project-scoped, so it cannot be seeded when the " +
			"team is created. A project created from a bare team gets a board with no columns. " +
			"409 `project_key_taken` when `key` is given and another project of the workspace has it.",
		Metadata: needs(auth.ProjectWrite),
	}, func(ctx context.Context, in *createProjectInput) (*createdOutput[projectBody], error) {
		me, _ := auth.FromContext(ctx)

		p, replayed, err := keyed(ctx, idem, me.AccountID, in.key(), "create-project", project.ErrNotFound,
			func(ctx context.Context) (project.Project, string, error) {
				p, err := projSvc.Create(ctx, me.AccountID, project.CreateParams{
					TeamID: in.Body.TeamID,
					Name:   in.Body.Name,
					Bare:   in.Body.Bare,
					Key:    in.Body.Key,
				})
				return p, p.ID, err
			},
			func(ctx context.Context, id string) (project.Project, error) {
				return projSvc.Get(ctx, me.AccountID, id)
			})
		if err != nil {
			return nil, projectError(err)
		}

		if !replayed {
			if ws, err := projSvc.WorkspaceID(ctx, p.ID); err == nil {
				feed.publishProject(ws, me.AccountID, p)
			}
		}

		return created(in.key(), replayed, asProjectBody(p)), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-project",
		Method:      http.MethodGet,
		Path:        V1 + "/projects/{id}",
		Summary:     "Fetch one project",
		Metadata:    needs(auth.ProjectRead),
	}, func(ctx context.Context, in *projectInput) (*projectOutput, error) {
		me, _ := auth.FromContext(ctx)

		p, err := projSvc.Get(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, projectError(err)
		}

		return &projectOutput{Body: asProjectBody(p)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-project",
		Method:      http.MethodPut,
		Path:        V1 + "/projects/{id}",
		Summary:     "Rename a project, or change its key",
		Description: "Last write wins: a project has no version, so there is no `If-Match`. Project names are not " +
			"unique; keys are, within the workspace, and a taken one is 409 `project_key_taken`. " +
			"Announced as `project.updated`.",
		Metadata: needs(auth.ProjectWrite),
	}, func(ctx context.Context, in *renameProjectInput) (*projectOutput, error) {
		me, _ := auth.FromContext(ctx)

		p, err := projSvc.Update(ctx, me.AccountID, in.ID, project.UpdateParams{Name: in.Body.Name, Key: in.Body.Key})
		if err != nil {
			return nil, projectError(err)
		}

		if ws, err := projSvc.WorkspaceID(ctx, p.ID); err == nil {
			feed.publishProject(ws, me.AccountID, p)
		}

		return &projectOutput{Body: asProjectBody(p)}, nil
	})

	registerList(api, listSpec[projectBody]{
		OperationID: "list-projects",
		Permission:  auth.ProjectRead,
		Path:        V1 + "/projects/list",
		Summary:     "List the workspace's projects (a read - see the description for why it is a POST)",
		Fields:      project.Fields,
		Run: func(ctx context.Context, accountID string, req listRequest) (listPage[projectBody], error) {
			p := project.ListParams{Sort: req.Sort, Limit: req.Limit, Cursor: req.Cursor}
			if req.Filter != nil {
				p.Filter = *req.Filter
			}

			page, err := projSvc.List(ctx, accountID, p)
			if err != nil {
				return listPage[projectBody]{}, err
			}

			items := make([]projectBody, len(page.Projects))
			for i, pr := range page.Projects {
				items[i] = asProjectBody(pr)
			}

			return listPage[projectBody]{Items: items, NextCursor: page.NextCursor, HasMore: page.HasMore}, nil
		},
	})
}
