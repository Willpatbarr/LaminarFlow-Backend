/*
╔═ mcp_dashboard.go ════════════════════════════════════════════════════════════════════
║  the MCP tools for the dashboard, and for finding what goes on it
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      registerMCPDashboard    func
║      boardView               struct   what get_dashboard answers
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      newMCPServer  →  registerMCPDashboard
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/dashboard"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/filter"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/milestone"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/savedview"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/team"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The stored dashboard is ids. An agent asked "what does my dashboard say" or "take the
// Cascade pin off" needs names and numbers, so these tools answer with what the person
// sees: the project's name, the status's name and its count, the first tickets of a list.
// The rules for both (which milestone is current, what order a list is in) are the app's,
// DashboardFacts.swift; change them together.

type boardView struct {
	Version  int       `json:"version"`
	Projects []boxView `json:"projects"`
}

type boxView struct {
	ProjectID string      `json:"project_id"`
	Project   string      `json:"project"`
	Missing   bool        `json:"missing,omitempty"`
	Position  int         `json:"position"`
	Color     string      `json:"color"`
	Icon      string      `json:"icon"`
	FreeCells int         `json:"free_cells"`
	Pieces    []pieceView `json:"pieces"`
}

type pieceView struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Position int    `json:"position"`

	// count and list
	StatusID *string         `json:"status_id,omitempty"`
	Status   string          `json:"status,omitempty"`
	Count    *int            `json:"count,omitempty"`
	Tickets  []ticketGlimpse `json:"tickets,omitempty"`

	// milestone and progress
	MilestoneID string  `json:"milestone_id,omitempty"`
	Milestone   string  `json:"milestone,omitempty"`
	Current     bool    `json:"follows_current_milestone,omitempty"`
	Done        *int    `json:"done,omitempty"`
	Left        *int    `json:"left,omitempty"`
	Total       *int    `json:"total,omitempty"`
	TargetDate  *string `json:"target_date,omitempty"`

	// pin
	Pin *pinView `json:"pin,omitempty"`

	// Missing: the status, milestone or pinned item is gone.
	Missing bool `json:"missing,omitempty"`
}

type ticketGlimpse struct {
	ID         string  `json:"id"`
	Identifier *string `json:"identifier"`
	Title      string  `json:"title"`
}

type pinView struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
}

// listedTickets is how many tickets the app's list piece shows.
const listedTickets = 3

// saveBoxTries is how many times in all save_dashboard_project reads the dashboard and
// changes it, when each time the app adds the project in between.
const saveBoxTries = 3

type saveBoxArgs struct {
	ProjectID string `json:"project_id" jsonschema:"the project, from list_projects"`
	Color     string `json:"color,omitempty" jsonschema:"slate, blue, teal, green, amber, clay, rust or violet; omit to keep, or on a new box for the least used"`
	Icon      string `json:"icon,omitempty" jsonschema:"an SF Symbol name the app offers, for example folder.fill, gamecontroller.fill, book.fill, leaf.fill; a wrong one is refused with the whole list; omit to keep, or on a new box for folder.fill"`
	Position  int    `json:"position,omitempty" jsonschema:"its place among the projects, 1 is first; omit to keep, or on a new box for the end"`
}

type savePieceArgs struct {
	ID          string `json:"id,omitempty" jsonschema:"the piece to change, from get_dashboard; omit to add a new one"`
	ProjectID   string `json:"project_id,omitempty" jsonschema:"new piece only: the project whose box it goes in"`
	Kind        string `json:"kind,omitempty" jsonschema:"new piece only: count, list, milestone, progress or pin"`
	Status      string `json:"status,omitempty" jsonschema:"count and list: the status by name, for example In Progress, or the word none for tickets with no status"`
	StatusID    string `json:"status_id,omitempty" jsonschema:"or the status by id, from list_statuses"`
	MilestoneID string `json:"milestone_id,omitempty" jsonschema:"milestone and progress: from list_milestones, or the word current for whichever is being worked on, which is the default"`
	PinType     string `json:"pin_type,omitempty" jsonschema:"pin: ticket, document, folder, epic, sprint, milestone, view or link"`
	PinID       string `json:"pin_id,omitempty" jsonschema:"pin: the id of what to pin; not for a link"`
	LinkURL     string `json:"link_url,omitempty" jsonschema:"pin_type link: an http, https, laminarview or laminarmap address"`
	LinkTitle   string `json:"link_title,omitempty" jsonschema:"pin_type link: the name shown"`
	Position    int    `json:"position,omitempty" jsonschema:"its place among the box's pieces, 1 is first; omit to keep, or on a new piece for the end"`
}

type undoArgs struct {
	ToVersion *int `json:"to_version,omitempty" jsonschema:"the version to go back to; omit for the one before the latest change"`
}

type listFoldersArgs struct {
	ProjectID string `json:"project_id" jsonschema:"the project, from list_projects"`
}

type listViewsArgs struct {
	TeamID string `json:"team_id" jsonschema:"the team, from list_teams"`
}

func registerMCPDashboard(s *mcp.Server, perms map[string]auth.Permission, d *mcpDeps) {
	addMCPTool(s, perms, "list_milestones",
		"Lists a project's milestones: {id, project_id, name, description (Markdown), target_date}.",
		auth.TicketRead, false, func(ctx context.Context, me auth.Identity, in projectIDArgs) (any, error) {
			if err := requireIDs("project_id", in.ProjectID); err != nil {
				return nil, err
			}

			ms, err := d.milestones.List(ctx, me.AccountID, in.ProjectID)
			if err != nil {
				return nil, milestoneError(err)
			}

			return pageOf(mapped(ms, asMilestoneBody), "", false), nil
		})

	addMCPTool(s, perms, "list_epics",
		"Lists a project's epics: {id, project_id, name, description (Markdown)}. Use an epic id as a ticket's epic_id.",
		auth.TicketRead, false, func(ctx context.Context, me auth.Identity, in projectIDArgs) (any, error) {
			if err := requireIDs("project_id", in.ProjectID); err != nil {
				return nil, err
			}

			es, err := d.epics.List(ctx, me.AccountID, in.ProjectID)
			if err != nil {
				return nil, epicError(err)
			}

			return pageOf(mapped(es, asEpicBody), "", false), nil
		})

	addMCPTool(s, perms, "list_document_folders",
		"Lists the folders a project's documents are filed in, by name: {id, project_id, parent_id, name}. parent_id is the folder it is inside.",
		auth.TicketRead, false, func(ctx context.Context, me auth.Identity, in listFoldersArgs) (any, error) {
			if err := requireIDs("project_id", in.ProjectID); err != nil {
				return nil, err
			}

			fs, err := d.documents.ListFolders(ctx, me.AccountID, in.ProjectID)
			if err != nil {
				return nil, folderError(err)
			}

			return pageOf(mapped(fs, asFolderBody), "", false), nil
		})

	addMCPTool(s, perms, "list_views",
		"Lists a team's saved ticket views by name: {id, team_id, project_id, name, layout}.",
		auth.TicketRead, false, func(ctx context.Context, me auth.Identity, in listViewsArgs) (any, error) {
			if err := requireIDs("team_id", in.TeamID); err != nil {
				return nil, err
			}

			pg, err := d.views.List(ctx, me.AccountID, savedview.ListParams{TeamID: in.TeamID, Limit: 200})
			if err != nil {
				return nil, savedViewError(err)
			}

			return pageOf(mapped(pg.Views, asSavedViewBody), "", false), nil
		})

	addMCPTool(s, perms, "get_dashboard",
		"Reads the person's dashboard as they see it: {version, projects}. Each project is one box {project_id, project, position, color, icon, "+
			"free_cells, pieces}, and each piece is {id, kind, position} plus what it shows. count: how many tickets are in a status. list: that status's "+
			"first tickets. milestone and progress: how much of a milestone is done. pin: one thing a click away. `missing` marks a status, milestone "+
			"or pin that no longer exists, or a project the person can no longer open. A box has 8 cells: count and pin take 1, milestone and progress 2, list 4.",
		auth.TicketRead, false, func(ctx context.Context, me auth.Identity, _ struct{}) (any, error) {
			dash, err := d.dashboards.Get(ctx, me.AccountID)
			if err != nil {
				return nil, dashboardError(err)
			}

			return d.boardView(ctx, me, dash)
		})

	addMCPTool(s, perms, "save_dashboard_project",
		"Puts a project on the person's dashboard, or changes the colour, icon or position of one already there. Send only what changes. A new box is "+
			"empty; fill it with save_dashboard_piece. Returns {version, project} with the box as get_dashboard shows it. The app shows it at once, and "+
			"undo_dashboard takes it back.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in saveBoxArgs) (any, error) {
			if err := requireIDs("project_id", in.ProjectID); err != nil {
				return nil, err
			}
			p, err := d.projects.Get(ctx, me.AccountID, in.ProjectID)
			if err != nil {
				return nil, projectError(err)
			}

			// The app can add the same project after this has read the dashboard. The box is then
			// there to change, so read again, up to saveBoxTries times.
			for try := 1; ; try++ {
				dash, err := d.dashboards.Get(ctx, me.AccountID)
				if err != nil {
					return nil, dashboardError(err)
				}

				change := dashboard.Change{Do: dashboard.AddProject, ProjectID: p.ID, Hue: strings.ToLower(in.Color), Symbol: in.Icon}
				changes := []dashboard.Change{change}

				at := slices.IndexFunc(dash.Boxes, func(b dashboard.Box) bool { return b.ProjectID == p.ID })
				if at < 0 {
					changes[0].Position = fromOne(in.Position)
				} else {
					changes[0].Do = dashboard.SetProject
					if in.Position > 0 {
						rest := slices.Delete(slices.Clone(dash.Boxes), at, at+1)
						move := dashboard.Change{Do: dashboard.MoveProject, ProjectID: p.ID}
						if in.Position <= len(rest) {
							move.BeforeProjectID = rest[in.Position-1].ProjectID
						}
						changes = append(changes, move)
					}
				}

				out, err := d.change(ctx, me, p.ID, changes...)
				if errors.Is(err, dashboard.ErrBoxExists) && try < saveBoxTries {
					continue
				}

				return out, err
			}
		})

	addMCPTool(s, perms, "remove_dashboard_project",
		"Takes a project's box, with its pieces, off the person's dashboard. The project itself is not touched. Returns {version}. undo_dashboard takes it back.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in projectIDArgs) (any, error) {
			return d.change(ctx, me, "", dashboard.Change{Do: dashboard.RemoveProject, ProjectID: in.ProjectID})
		})

	addMCPTool(s, perms, "save_dashboard_piece",
		"Adds a piece to a project's box on the person's dashboard, or changes one when id is sent. New: project_id, kind, and for that kind: "+
			"count and list need status (or status_id); milestone and progress take milestone_id, and follow the current milestone without one; pin needs "+
			"pin_type with pin_id, or with link_url for a link. Change: id and only what changes. The project must already be on the dashboard "+
			"(save_dashboard_project). Fails with dashboard_full when the box has no room. Returns {version, project} with the box as get_dashboard shows it.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in savePieceArgs) (any, error) {
			return d.savePiece(ctx, me, in)
		})

	addMCPTool(s, perms, "remove_dashboard_piece",
		"Takes one piece off the person's dashboard. What it showed is not touched. Returns {version, project}. undo_dashboard takes it back.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in idArgs) (any, error) {
			dash, err := d.dashboards.Get(ctx, me.AccountID)
			if err != nil {
				return nil, dashboardError(err)
			}
			box, _, ok := dashboard.Find(dash.Boxes, in.ID)
			if !ok {
				return nil, dashboardError(dashboard.ErrPieceNotFound)
			}

			return d.change(ctx, me, box.ProjectID, dashboard.Change{Do: dashboard.RemovePiece, PieceID: in.ID})
		})

	addMCPTool(s, perms, "undo_dashboard",
		"Puts the person's dashboard back to an earlier version, as a new version, and returns it as get_dashboard does. Without to_version that is the "+
			"one before the latest change, whoever made it. To undo several changes of your own at once, send the version the dashboard had before the "+
			"first of them. The last 50 versions are kept. The box of a project deleted since does not come back.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in undoArgs) (any, error) {
			res, err := d.dashboards.Undo(ctx, me.AccountID, in.ToVersion)
			if err != nil {
				return nil, dashboardError(err)
			}
			if res.Changed {
				d.feed.publishDashboard(ctx, d.accounts, me.AccountID, me.AccountID, res.Dashboard)
			}

			return d.boardView(ctx, me, res.Dashboard)
		})
}

func mapped[In, Out any](in []In, f func(In) Out) []Out {
	out := make([]Out, len(in))
	for i, v := range in {
		out[i] = f(v)
	}

	return out
}

// fromOne turns a tool's position, counted from 1 with 0 meaning "not given", into a
// change's, counted from 0.
func fromOne(position int) *int {
	if position <= 0 {
		return nil
	}
	position--

	return &position
}

// badArgument is a 422 naming the tool argument at fault.
func badArgument(name, message string) error {
	return newFieldError(defaultCode(http.StatusUnprocessableEntity), name+" "+message, name, message)
}

// checkIDs refuses an argument that is not an id, by name. An agent that sends a ticket's
// identifier (WWO-12) should hear so rather than get a database error. An empty one passes:
// it is an optional argument nobody sent. requireIDs is for the rest.
func checkIDs(args ...string) error {
	for i := 0; i+1 < len(args); i += 2 {
		if v := args[i+1]; v != "" && !dashboard.IsID(v) {
			return notAnID(args[i])
		}
	}

	return nil
}

// requireIDs is checkIDs for arguments the tool cannot do without: empty is refused too.
func requireIDs(args ...string) error {
	for i := 0; i+1 < len(args); i += 2 {
		if !dashboard.IsID(args[i+1]) {
			return notAnID(args[i])
		}
	}

	return nil
}

func notAnID(name string) error {
	const message = "must be an id (a UUID); ticket identifiers like BEA-1 are not accepted, use search or the list tools to get the id"

	return newFieldError(defaultCode(http.StatusUnprocessableEntity), name+" "+message, "arguments."+name, message)
}

// change applies changes, announces them, and answers with the box they were about.
func (d *mcpDeps) change(ctx context.Context, me auth.Identity, projectID string, changes ...dashboard.Change) (any, error) {
	res, err := d.dashboards.Apply(ctx, me.AccountID, changes, true)
	if err != nil {
		return nil, dashboardError(err)
	}
	if res.Changed {
		d.feed.publishDashboard(ctx, d.accounts, me.AccountID, me.AccountID, res.Dashboard)
	}

	out := map[string]any{"version": res.Dashboard.Version}
	for i, b := range res.Dashboard.Boxes {
		if projectID != "" && b.ProjectID == projectID {
			if out["project"], err = d.boxView(ctx, me, i, b); err != nil {
				return nil, err
			}
		}
	}

	return out, nil
}

func (d *mcpDeps) savePiece(ctx context.Context, me auth.Identity, in savePieceArgs) (any, error) {
	milestoneID := in.MilestoneID
	if strings.EqualFold(milestoneID, "current") {
		milestoneID = ""
	}
	if err := checkIDs("id", in.ID, "project_id", in.ProjectID, "status_id", in.StatusID, "milestone_id", milestoneID, "pin_id", in.PinID); err != nil {
		return nil, err
	}

	dash, err := d.dashboards.Get(ctx, me.AccountID)
	if err != nil {
		return nil, dashboardError(err)
	}

	var (
		piece     dashboard.Piece
		projectID = strings.ToLower(in.ProjectID)
		adding    = in.ID == ""
	)

	if adding {
		if projectID == "" || in.Kind == "" {
			return nil, badArgument("arguments", "need project_id and kind for a new piece, or id to change one")
		}
		if dashboard.Cells(in.Kind) == 0 {
			return nil, badArgument("kind", "must be one of count, list, milestone, progress, pin")
		}
		piece = dashboard.Piece{ID: newUUID(), Kind: in.Kind}
	} else {
		box, p, ok := dashboard.Find(dash.Boxes, in.ID)
		if !ok {
			return nil, dashboardError(dashboard.ErrPieceNotFound)
		}
		if in.Kind != "" && in.Kind != p.Kind {
			return nil, badArgument("kind", "cannot be changed; remove the piece and add another")
		}
		if projectID != "" && projectID != box.ProjectID {
			return nil, badArgument("project_id", "cannot be changed; remove the piece and add it to the other project")
		}
		piece, projectID = p, box.ProjectID
	}

	changed, err := d.fillPiece(ctx, me, projectID, &piece, in, adding)
	if err != nil {
		return nil, err
	}

	if adding {
		return d.change(ctx, me, projectID, dashboard.Change{
			Do: dashboard.AddPiece, ProjectID: projectID, Piece: &piece, Position: fromOne(in.Position)})
	}

	var changes []dashboard.Change
	if changed {
		changes = append(changes, dashboard.Change{Do: dashboard.SetPiece, Piece: &piece})
	}
	if in.Position > 0 {
		changes = append(changes, dashboard.Change{Do: dashboard.MovePiece, PieceID: piece.ID, Position: fromOne(in.Position)})
	}
	if len(changes) == 0 {
		return nil, badArgument("arguments", "say nothing to change for a "+piece.Kind+" piece")
	}

	return d.change(ctx, me, projectID, changes...)
}

// fillPiece reads the arguments the piece's kind takes, and proves each names something the
// project really has: an agent that made an id up must hear it, not leave an empty tile.
func (d *mcpDeps) fillPiece(ctx context.Context, me auth.Identity, projectID string, p *dashboard.Piece, in savePieceArgs, adding bool) (bool, error) {
	switch p.Kind {
	case dashboard.Count, dashboard.List:
		if in.Status == "" && in.StatusID == "" {
			if adding {
				return false, badArgument("status", "is required for a "+p.Kind+" piece: a status name, or none")
			}

			return false, nil
		}
		if strings.EqualFold(in.Status, "none") {
			p.StatusID = nil

			return true, nil
		}

		statuses, err := d.statusesOf(ctx, me, projectID)
		if err != nil {
			return false, err
		}
		names := make([]string, len(statuses))
		for i, st := range statuses {
			if st.ID == strings.ToLower(in.StatusID) || (in.StatusID == "" && strings.EqualFold(st.Name, strings.TrimSpace(in.Status))) {
				p.StatusID = &statuses[i].ID

				return true, nil
			}
			names[i] = st.Name
		}

		return false, badArgument("status", "is not one of the project's statuses, which are "+strings.Join(names, ", "))

	case dashboard.Milestone, dashboard.Progress:
		if in.MilestoneID == "" {
			return false, nil
		}
		if strings.EqualFold(in.MilestoneID, "current") {
			p.MilestoneID = nil

			return true, nil
		}

		m, err := d.milestones.Get(ctx, me.AccountID, in.MilestoneID)
		if err != nil {
			return false, milestoneError(err)
		}
		if m.ProjectID != projectID {
			return false, badArgument("milestone_id", "is a milestone of another project")
		}
		p.MilestoneID = &m.ID

		return true, nil
	}

	if in.PinType == "" && in.PinID == "" && in.LinkURL == "" && in.LinkTitle == "" {
		if adding {
			return false, badArgument("pin_type", "is required for a pin")
		}

		return false, nil
	}

	pin := dashboard.Pin{Type: in.PinType, ID: in.PinID, Title: in.LinkTitle, URL: in.LinkURL}
	if p.Pin != nil {
		pin.Type = cmp.Or(pin.Type, p.Pin.Type)
		if pin.Type == p.Pin.Type {
			pin.ID, pin.Title, pin.URL = cmp.Or(pin.ID, p.Pin.ID), cmp.Or(pin.Title, p.Pin.Title), cmp.Or(pin.URL, p.Pin.URL)
		}
	}
	if pin.Type != dashboard.PinLink {
		if !slices.Contains(dashboard.PinTypes, pin.Type) {
			return false, badArgument("pin_type", "must be one of "+strings.Join(dashboard.PinTypes, ", "))
		}
		if pin.ID == "" {
			return false, badArgument("pin_id", "is required for a "+pin.Type)
		}
		if _, err := d.pinTitle(ctx, me, pin); err != nil {
			return false, err
		}
	}
	p.Pin = &pin

	return true, nil
}

func (d *mcpDeps) statusesOf(ctx context.Context, me auth.Identity, projectID string) ([]team.Status, error) {
	p, err := d.projects.Get(ctx, me.AccountID, projectID)
	if err != nil {
		return nil, projectError(err)
	}
	t, err := d.teams.Get(ctx, me.AccountID, p.TeamID)
	if err != nil {
		return nil, teamError(err)
	}

	return t.Statuses, nil
}

// pinTitle is the name of what a pin points at, or the 404 of it being gone.
func (d *mcpDeps) pinTitle(ctx context.Context, me auth.Identity, pin dashboard.Pin) (string, error) {
	switch pin.Type {
	case dashboard.PinTicket:
		t, err := d.tickets.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", ticketError(ctx, d.accounts, err)
		}

		return t.Title, nil
	case dashboard.PinDocument:
		doc, err := d.documents.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", documentError(err)
		}

		return doc.Title, nil
	case dashboard.PinFolder:
		f, err := d.documents.GetFolder(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", folderError(err)
		}

		return f.Name, nil
	case dashboard.PinEpic:
		e, err := d.epics.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", epicError(err)
		}

		return e.Name, nil
	case dashboard.PinSprint:
		sp, err := d.sprints.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", sprintError(err)
		}

		return sp.Name, nil
	case dashboard.PinMilestone:
		m, err := d.milestones.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", milestoneError(err)
		}

		return m.Name, nil
	case dashboard.PinView:
		v, err := d.views.Get(ctx, me.AccountID, pin.ID)
		if err != nil {
			return "", savedViewError(err)
		}

		return v.Name, nil
	}

	return cmp.Or(pin.Title, pin.URL), nil
}

// gone is whether an error is the thing having been deleted, or being out of reach.
func gone(err error) bool {
	var se huma.StatusError

	return errors.As(err, &se) && se.GetStatus() == http.StatusNotFound
}

func (d *mcpDeps) boardView(ctx context.Context, me auth.Identity, dash dashboard.Dashboard) (boardView, error) {
	out := boardView{Version: dash.Version, Projects: make([]boxView, len(dash.Boxes))}
	for i, b := range dash.Boxes {
		v, err := d.boxView(ctx, me, i, b)
		if err != nil {
			return boardView{}, err
		}
		out.Projects[i] = v
	}

	return out, nil
}

func (d *mcpDeps) boxView(ctx context.Context, me auth.Identity, at int, b dashboard.Box) (boxView, error) {
	out := boxView{ProjectID: b.ProjectID, Position: at + 1, Color: b.Hue, Icon: b.Symbol, FreeCells: b.Room(),
		Pieces: make([]pieceView, len(b.Pieces))}
	for i, p := range b.Pieces {
		out.Pieces[i] = pieceView{ID: p.ID, Kind: p.Kind, Position: i + 1}
	}

	project, err := d.projects.Get(ctx, me.AccountID, b.ProjectID)
	if err != nil {
		if err = projectError(err); gone(err) {
			out.Missing = true

			return out, nil
		}

		return boxView{}, err
	}
	out.Project = project.Name

	statuses, err := d.statusesOf(ctx, me, b.ProjectID)
	if err != nil {
		return boxView{}, err
	}
	tally, err := d.tickets.Tally(ctx, me.AccountID, b.ProjectID)
	if err != nil {
		return boxView{}, err
	}
	milestones, err := d.milestones.List(ctx, me.AccountID, b.ProjectID)
	if err != nil {
		return boxView{}, milestoneError(err)
	}

	for i, p := range b.Pieces {
		v := &out.Pieces[i]

		switch p.Kind {
		case dashboard.Count, dashboard.List:
			v.StatusID, v.Status = p.StatusID, "No status"
			if p.StatusID != nil {
				at := slices.IndexFunc(statuses, func(st team.Status) bool { return st.ID == *p.StatusID })
				if at < 0 {
					v.Status, v.Missing = "", true

					continue
				}
				v.Status = statuses[at].Name
			}

			n := 0
			for _, t := range tally {
				if strOrEmpty(t.StatusID) == strOrEmpty(p.StatusID) {
					n += t.Count
				}
			}
			v.Count = &n

			if p.Kind == dashboard.List {
				if v.Tickets, err = d.firstTickets(ctx, me, b.ProjectID, p.StatusID); err != nil {
					return boxView{}, err
				}
			}

		case dashboard.Milestone, dashboard.Progress:
			v.Current = p.MilestoneID == nil

			m := currentMilestone(milestones, statuses, tally)
			if p.MilestoneID != nil {
				m = nil
				if at := slices.IndexFunc(milestones, func(x milestone.Milestone) bool { return x.ID == *p.MilestoneID }); at >= 0 {
					m = &milestones[at]
				}
			}
			if m == nil {
				v.Missing = true

				continue
			}

			st := standing(m.ID, statuses, tally)
			left := st.total - st.done
			v.MilestoneID, v.Milestone, v.TargetDate = m.ID, m.Name, m.TargetDate
			v.Done, v.Left, v.Total = &st.done, &left, &st.total

		case dashboard.PinKind:
			v.Pin = &pinView{Type: p.Pin.Type, ID: p.Pin.ID, URL: p.Pin.URL}
			title, err := d.pinTitle(ctx, me, *p.Pin)
			if err != nil {
				if !gone(err) {
					return boxView{}, err
				}
				v.Missing = true
			}
			v.Pin.Title = title
		}
	}

	return out, nil
}

// firstTickets is what a list piece shows: the top of the status's board column.
func (d *mcpDeps) firstTickets(ctx context.Context, me auth.Identity, projectID string, statusID *string) ([]ticketGlimpse, error) {
	status := filter.Condition{Field: "status", Op: filter.IsNull}
	if statusID != nil {
		status = filter.Condition{Field: "status", Op: filter.Eq, Value: *statusID}
	}

	pg, err := d.tickets.List(ctx, me.AccountID, ticket.ListParams{
		Filter: filter.Group{Op: filter.And, Conditions: []filter.Condition{{Field: "project", Op: filter.Eq, Value: projectID}, status}},
		Sort:   []filter.Order{{Field: "position"}},
		Limit:  listedTickets,
	})
	if err != nil {
		return nil, fmt.Errorf("dashboard: list piece: %w", err)
	}

	return mapped(pg.Tickets, func(t ticket.Ticket) ticketGlimpse {
		return ticketGlimpse{ID: t.ID, Identifier: t.Identifier, Title: t.Title}
	}), nil
}

type milestoneStanding struct{ total, done, doing int }

func standing(milestoneID string, statuses []team.Status, tally []ticket.Tally) milestoneStanding {
	category := map[string]string{}
	for _, st := range statuses {
		category[st.ID] = st.Category
	}

	var s milestoneStanding
	for _, t := range tally {
		if strOrEmpty(t.MilestoneID) != milestoneID {
			continue
		}
		s.total += t.Count
		switch category[strOrEmpty(t.StatusID)] {
		case "done":
			s.done += t.Count
		case "in_progress":
			s.doing += t.Count
		}
	}

	return s
}

// currentMilestone is DashboardFacts.currentMilestone. Nothing marks a milestone as the
// current one, so: of those with something left, the one due first; without dates, the one
// with the most tickets in progress, then the most done. With nothing left anywhere, one
// with no tickets yet, then a finished one.
func currentMilestone(milestones []milestone.Milestone, statuses []team.Status, tally []ticket.Tally) *milestone.Milestone {
	if len(milestones) == 0 {
		return nil
	}

	group := func(s milestoneStanding) int {
		switch {
		case s.total == 0:
			return 1
		case s.done < s.total:
			return 0
		}

		return 2
	}
	date := func(m milestone.Milestone) string { return cmp.Or(strOrEmpty(m.TargetDate), "~") }

	best := slices.MinFunc(milestones, func(a, b milestone.Milestone) int {
		x, y := standing(a.ID, statuses, tally), standing(b.ID, statuses, tally)

		return cmp.Or(
			cmp.Compare(group(x), group(y)),
			cmp.Compare(date(a), date(b)),
			cmp.Compare(y.doing, x.doing),
			cmp.Compare(y.done, x.done),
			cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)),
		)
	})

	return &best
}

// newUUID is a random (version 4) uuid, for a piece: the id is the caller's to make, so the
// app can add one while it is offline.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
