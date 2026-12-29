/*
╔═ team_columns.go ═════════════════════════════════════════════════════════════════════
║  http handlers · the board columns a whole team shares
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      CodeTeamColumnsConflict    const
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI  →  GET · PUT /api/v1/teams/{id}/board-columns
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/board"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/textlimit"

	"github.com/danielgtaylor/huma/v2"
)

// CodeTeamColumnsConflict is a 409: the columns were changed since the version sent.
const CodeTeamColumnsConflict = "team_columns_conflict"

type teamColumnBody struct {
	ID        *string  `json:"id" required:"true" nullable:"true" format:"uuid" doc:"Null for a column that is not stored yet. The team's column, not a board's: each board's copy has its own id."`
	Name      string   `json:"name" required:"true" minLength:"1" maxLength:"100" doc:"The column's own label, not a status name."`
	IsVisible bool     `json:"is_visible" required:"true" doc:"Whether the boards show it."`
	StatusIDs []string `json:"status_ids" required:"true" nullable:"false" maxItems:"200" format:"uuid" doc:"The statuses it shows, in the order their tickets are grouped. A status is in at most one column. A ticket dropped in the column takes the first."`
}

type teamColumnsOutput struct {
	Body struct {
		Version int              `json:"version" doc:"Send it back with a PUT. 0: never saved, so each board still has its own columns and these are the oldest board's."`
		Columns []teamColumnBody `json:"columns" nullable:"false" doc:"In order."`
		Boards  int              `json:"boards" doc:"How many boards the team has."`
		Differ  int              `json:"differ" doc:"How many of them saving these columns unchanged would alter. 0 once saved."`
	}
}

type teamColumnsInput struct {
	ID string `path:"id" format:"uuid"`
}

type saveTeamColumnsInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Version int              `json:"version" required:"true" minimum:"0" doc:"The version these were edited from."`
		Columns []teamColumnBody `json:"columns" required:"true" nullable:"false" maxItems:"50" doc:"The whole list, in order. It replaces the one stored."`
	}
}

func asTeamColumns(c board.TeamColumns) *teamColumnsOutput {
	out := &teamColumnsOutput{}
	out.Body.Version, out.Body.Boards, out.Body.Differ = c.Version, c.Boards, c.Differ
	out.Body.Columns = make([]teamColumnBody, len(c.Columns))
	for i, one := range c.Columns {
		b := teamColumnBody{Name: one.Name, IsVisible: one.IsVisible, StatusIDs: one.StatusIDs}
		if b.StatusIDs == nil {
			b.StatusIDs = []string{}
		}
		if one.ID != "" {
			b.ID = &one.ID
		}
		out.Body.Columns[i] = b
	}

	return out
}

func teamColumnsError(err error) error {
	var ce *board.TeamColumnError
	switch {
	case errors.Is(err, board.ErrTeamNotFound):
		return NewError(http.StatusNotFound, CodeTeamNotFound, "no such team")
	case errors.Is(err, board.ErrTeamColumnsStale):
		return NewError(http.StatusConflict, CodeTeamColumnsConflict, "the columns were changed since you read them")
	case errors.Is(err, board.ErrNoTeamColumns):
		return newFieldError(defaultCode(http.StatusUnprocessableEntity), "the statuses need a column", "body.columns", "a team with statuses needs at least one column")
	case errors.As(err, &ce):
		at := fmt.Sprintf("body.columns[%d]", ce.Index)
		var fe *textlimit.FieldError
		switch {
		case errors.As(err, &fe):
			return newFieldError(defaultCode(http.StatusUnprocessableEntity), "the name was not accepted", at+".name", fe.Message())
		case errors.Is(err, board.ErrColumnNotFound):
			return newFieldError(CodeColumnNotFound, "a column is not one this team has", at+".id", "no such column of this team, or it is in the list twice")
		case errors.Is(err, board.ErrStatusMapped):
			return newFieldError(CodeStatusAlreadyMapped, "a status is in two columns", fmt.Sprintf("%s.status_ids[%d]", at, ce.Status), "already in a column of this list")
		case errors.Is(err, board.ErrStatusNotFound):
			return newFieldError(CodeStatusNotFound, "a status is not one this team has", fmt.Sprintf("%s.status_ids[%d]", at, ce.Status), "no such status of this team")
		}
	}

	return err
}

/*
┌─ api ───────────────────────────────────────────
│  registers the team column operations
├─ in ────────────────────────────────────────────
│      api     huma.API
│      svc     *board.Service    nil only for cmd/openapi
│      feed    ticketFeed        announces every board a save changed
*/

func registerTeamColumns(api huma.API, svc *board.Service, feed ticketFeed) {
	huma.Register(api, huma.Operation{
		OperationID: "get-team-board-columns",
		Method:      http.MethodGet,
		Path:        V1 + "/teams/{id}/board-columns",
		Summary:     "Read the columns every board of a team shares",
		Metadata:    needs(auth.TeamRead),
	}, func(ctx context.Context, in *teamColumnsInput) (*teamColumnsOutput, error) {
		me, _ := auth.FromContext(ctx)
		c, err := svc.TeamColumns(ctx, me.AccountID, in.ID)
		if err != nil {
			return nil, teamColumnsError(err)
		}

		return asTeamColumns(c), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "save-team-board-columns",
		Method:      http.MethodPut,
		Path:        V1 + "/teams/{id}/board-columns",
		Summary:     "Replace the columns on every board of a team",
		Description: "Takes the whole list, in order. `version` is the one that was read; if the columns have been saved since, the answer is a 409 " +
			"`team_columns_conflict` and nothing is written. From the first save on, the team's boards share these columns: a new project's board starts with them, " +
			"and a column edited through `/boards/{id}/columns` changes on every board. Tickets are not touched. Every status is in a column: one the list leaves out goes at the end of the first column that is not hidden. " +
			"The team's statuses take the order they have here, column by column. " +
			"Each status whose place changed is announced as `status.updated`, then each board as `board.updated`.",
		Metadata: needs(auth.TeamWrite),
	}, func(ctx context.Context, in *saveTeamColumnsInput) (*teamColumnsOutput, error) {
		me, _ := auth.FromContext(ctx)

		columns := make([]board.TeamColumn, len(in.Body.Columns))
		for i, c := range in.Body.Columns {
			columns[i] = board.TeamColumn{Name: c.Name, IsVisible: c.IsVisible, StatusIDs: c.StatusIDs}
			if c.ID != nil {
				columns[i].ID = *c.ID
			}
		}
		saved, err := svc.SaveTeamColumns(ctx, me.AccountID, in.ID, in.Body.Version, columns)
		if err != nil {
			return nil, teamColumnsError(err)
		}
		for _, st := range saved.Statuses {
			feed.publishStatus(saved.WorkspaceID, realtime.StatusUpdated, me.AccountID, in.ID, st)
		}
		feed.publishBoards(me.AccountID, saved.Boards)

		return asTeamColumns(saved.TeamColumns), nil
	})
}

// publishBoards announces each board as board.updated.
func (f ticketFeed) publishBoards(actorID string, boards []board.Board) {
	for _, b := range boards {
		f.publishBoard(b.WorkspaceID, realtime.BoardUpdated, actorID, b)
	}
}
