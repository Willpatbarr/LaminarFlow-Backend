package dashboard

import (
	"errors"
	"fmt"
	"testing"
)

func id(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func at(n int) *int { return &n }

func piece(n int, kind string) Piece {
	p := Piece{ID: id(n), Kind: kind}
	if kind == PinKind {
		p.Pin = &Pin{Type: PinTicket, ID: id(900 + n)}
	}

	return p
}

func addPiece(project, n int, kind string) Change {
	p := piece(n, kind)

	return Change{Do: AddPiece, ProjectID: id(project), Piece: &p}
}

// run applies changes that must all work.
func run(t *testing.T, boxes []Box, changes ...Change) []Box {
	t.Helper()

	for i, c := range changes {
		next, err := apply(boxes, c)
		if err != nil {
			t.Fatalf("change %d (%s): %v", i, c.Do, err)
		}
		boxes = next
	}

	return boxes
}

func order(boxes []Box) string {
	s := ""
	for _, b := range boxes {
		s += b.ProjectID[len(b.ProjectID)-1:]
		for _, p := range b.Pieces {
			s += ":" + p.ID[len(p.ID)-1:]
		}
		s += " "
	}

	return s
}

func TestProjectsAreAddedMovedAndRemoved(t *testing.T) {
	boxes := run(t, nil,
		Change{Do: AddProject, ProjectID: id(1)},
		Change{Do: AddProject, ProjectID: id(2)},
		Change{Do: AddProject, ProjectID: id(3), Position: at(0)},
	)
	if got := order(boxes); got != "3 1 2 " {
		t.Fatalf("after adding: %q", got)
	}
	if boxes[0].Hue == boxes[1].Hue || boxes[1].Hue == boxes[2].Hue || boxes[0].Symbol != "folder.fill" {
		t.Errorf("new boxes should differ in colour and have the folder: %+v", boxes)
	}

	boxes = run(t, boxes, Change{Do: MoveProject, ProjectID: id(2), BeforeProjectID: id(1)})
	if got := order(boxes); got != "3 2 1 " {
		t.Errorf("after moving 2 before 1: %q", got)
	}

	boxes = run(t, boxes, Change{Do: MoveProject, ProjectID: id(3)}, Change{Do: RemoveProject, ProjectID: id(2)})
	if got := order(boxes); got != "1 3 " {
		t.Errorf("after moving 3 to the end and removing 2: %q", got)
	}

	boxes = run(t, boxes, Change{Do: SetProject, ProjectID: id(1), Hue: "clay"})
	if boxes[0].Hue != "clay" || boxes[0].Symbol != "folder.fill" {
		t.Errorf("setting the colour alone: %+v", boxes[0])
	}
}

func TestPiecesAreAddedSetMovedAndRemoved(t *testing.T) {
	boxes := run(t, nil, Change{Do: AddProject, ProjectID: id(1)},
		addPiece(1, 1, Count), addPiece(1, 2, Progress), addPiece(1, 3, List))
	if boxes[0].Room() != 1 {
		t.Errorf("room = %d, want 1", boxes[0].Room())
	}

	status := "ABCDEF00-0000-4000-8000-000000000001"
	set := Piece{ID: id(1), Kind: Count, StatusID: &status, MilestoneID: &status}
	boxes = run(t, boxes, Change{Do: SetPiece, Piece: &set}, Change{Do: MovePiece, PieceID: id(3), Position: at(0)})
	if got := order(boxes); got != "1:3:1:2 " {
		t.Errorf("after the move: %q", got)
	}
	if p := boxes[0].Pieces[1]; p.StatusID == nil || *p.StatusID != "abcdef00-0000-4000-8000-000000000001" || p.MilestoneID != nil {
		t.Errorf("a count keeps its status, lower-case, and no milestone: %+v", p)
	}

	boxes = run(t, boxes, Change{Do: RemovePiece, PieceID: id(1)})
	if got := order(boxes); got != "1:3:2 " {
		t.Errorf("after removing: %q", got)
	}
}

func TestWhatDoesNotApplyIsRefused(t *testing.T) {
	full := []Change{{Do: AddProject, ProjectID: id(1)}, addPiece(1, 1, List), addPiece(1, 2, Progress), addPiece(1, 3, Count), addPiece(1, 4, PinKind)}
	grown := piece(3, Milestone)

	for name, c := range map[string]struct {
		change Change
		want   error
	}{
		"a full box":             {addPiece(1, 5, Count), ErrBoxFull},
		"growing in a full box":  {Change{Do: SetPiece, Piece: &grown}, ErrBoxFull},
		"a project twice":        {Change{Do: AddProject, ProjectID: id(1)}, ErrBoxExists},
		"a piece twice":          {addPiece(1, 1, Count), ErrPieceExists},
		"a project not there":    {addPiece(2, 9, Count), ErrBoxNotFound},
		"before one not there":   {Change{Do: MoveProject, ProjectID: id(1), BeforeProjectID: id(7)}, ErrBoxNotFound},
		"removing one not there": {Change{Do: RemovePiece, PieceID: id(9)}, ErrPieceNotFound},
	} {
		boxes := run(t, nil, full...)
		before := order(boxes)
		next, err := apply(boxes, c.change)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if order(next) != before {
			t.Errorf("%s: changed the layout from %q to %q", name, before, order(next))
		}
	}
}

func TestInvalidChangesSayWhichMember(t *testing.T) {
	link := func(u string) *Piece { return &Piece{ID: id(1), Kind: PinKind, Pin: &Pin{Type: PinLink, URL: u}} }

	for field, changes := range map[string][]Change{
		"hue":    {{Do: SetProject, ProjectID: id(1), Hue: "pink"}},
		"symbol": {{Do: SetProject, ProjectID: id(1), Symbol: "flying.saucer"}},
		"do":     {{Do: "explode"}},
		"piece.kind": {
			{Do: AddPiece, ProjectID: id(1), Piece: &Piece{ID: id(1), Kind: "weather"}},
		},
		"piece.pin": {{Do: AddPiece, ProjectID: id(1), Piece: &Piece{ID: id(1), Kind: PinKind}}},
		"piece.pin.url": {
			{Do: AddPiece, ProjectID: id(1), Piece: link("javascript:alert(1)")},
			{Do: AddPiece, ProjectID: id(1), Piece: link("file:///etc/passwd")},
			{Do: AddPiece, ProjectID: id(1), Piece: link("example.com")},
		},
	} {
		for _, c := range changes {
			var bad *Invalid
			if _, err := apply(run(t, nil, Change{Do: AddProject, ProjectID: id(1)}), c); !errors.As(err, &bad) || bad.Field != field {
				t.Errorf("%+v: %v, want invalid %s", c, err, field)
			}
		}
	}

	for _, u := range []string{"https://example.com/a", "http://localhost:3000", "laminarmap://open?path=/tmp"} {
		run(t, nil, Change{Do: AddProject, ProjectID: id(1)}, Change{Do: AddPiece, ProjectID: id(1), Piece: link(u)})
	}
}
