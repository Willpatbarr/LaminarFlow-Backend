/*
╔═ layout.go ═══════════════════════════════════════════════════════════════════════════
║  dashboard · boxes, pieces, and the changes made to them
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Box · Piece · Pin    struct
║      Change               struct
║      Icons                var
║      ErrBoxNotFound · ErrPieceNotFound · ErrBoxExists · ErrPieceExists
║      ErrBoxFull · ErrTooManyBoxes    error
║      Invalid              struct
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  /api/v1/dashboard · the MCP dashboard tools
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

// Package dashboard owns each account's dashboard: one box per project, each holding a few
// pieces. It keeps choices (which status, which milestone, what is pinned) and never what a
// piece says, which is read fresh from the tickets every time.
//
// Every write is a list of small Changes rather than a whole layout, because the app and an
// agent edit the same dashboard at the same time: "add this piece" applies whatever else
// happened meanwhile, where sending a whole layout back would undo the other's work.
package dashboard

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/hue"
)

// The kinds of piece, which are also what is stored.
const (
	Count     = "count"
	List      = "list"
	Milestone = "milestone"
	Progress  = "progress"
	PinKind   = "pin"
)

// What a pin may point at.
const (
	PinTicket    = "ticket"
	PinDocument  = "document"
	PinFolder    = "folder"
	PinEpic      = "epic"
	PinSprint    = "sprint"
	PinMilestone = "milestone"
	PinView      = "view"
	PinLink      = "link"
)

// PinTypes is the closed set of Pin.Type.
var PinTypes = []string{PinTicket, PinDocument, PinFolder, PinEpic, PinSprint, PinMilestone, PinView, PinLink}

// Capacity is a box's size in cells: two columns by four rows. Every kind's shape packs, so
// the cells adding up is the same as the pieces fitting (the app's tests prove it).
const Capacity = 8

// cells is each kind's share of a box.
var cells = map[string]int{Count: 1, PinKind: 1, Milestone: 2, Progress: 2, List: 4}

// Cells is how much of a box a kind takes; 0 for a kind there is none of.
func Cells(kind string) int { return cells[kind] }

const (
	// MaxBoxes bounds a dashboard. Far above what fits on a screen.
	MaxBoxes = 100

	// MaxChanges bounds one Apply.
	MaxChanges = 200

	maxTitle = 200
	maxURL   = 2000
)

// Icons is what the app offers for a box, by SF Symbol name. The app draws whatever is
// stored, and a name it does not have draws as nothing, so only these are accepted.
var Icons = []string{
	"folder.fill", "water.waves", "dumbbell.fill", "macwindow", "rectangle.split.2x1.fill", "camera.macro",
	"lock.fill", "graduationcap.fill", "person.2.fill", "gamecontroller.fill", "book.fill", "hammer.fill",
	"paintbrush.fill", "globe", "cart.fill", "heart.fill", "bolt.fill", "leaf.fill",
	"music.note", "camera.fill", "chart.bar.fill", "terminal.fill", "house.fill", "star.fill",
}

// hueOrder is the order new boxes take their colours in: the app's.
var hueOrder = []string{"teal", "blue", "green", "violet", "clay", "rust", "amber", "slate"}

var (
	ErrBoxNotFound   = errors.New("dashboard: that project is not on the dashboard")
	ErrPieceNotFound = errors.New("dashboard: no such piece on the dashboard")
	ErrBoxExists     = errors.New("dashboard: that project is already on the dashboard")
	ErrPieceExists   = errors.New("dashboard: a piece with that id is already on the dashboard")
	ErrBoxFull       = errors.New("dashboard: the piece does not fit in the project's box")
	ErrTooManyBoxes  = errors.New("dashboard: the dashboard has as many projects as it can hold")
)

// Invalid is a change that is wrong in itself, whatever the dashboard looks like. Field is
// the member at fault.
type Invalid struct {
	Field  string
	Reason string
}

func (e *Invalid) Error() string { return "dashboard: " + e.Field + " " + e.Reason }

// Pin is something one click away. ID is set for everything but a link, Title and URL only
// for a link.
type Pin struct {
	Type  string `json:"type" enum:"ticket,document,folder,epic,sprint,milestone,view,link"`
	ID    string `json:"id,omitempty" format:"uuid" doc:"What is pinned. Required for everything but a link."`
	Title string `json:"title,omitempty" maxLength:"200" doc:"A link's name; its address is shown without one."`
	URL   string `json:"url,omitempty" maxLength:"2000" doc:"A link's address: http, https, laminarview or laminarmap."`
}

// Piece is one tile. StatusID belongs to count and list, where null is the tickets with no
// status; MilestoneID to milestone and progress, where null is the project's current
// milestone, whichever that is on the day; Pin to pin.
type Piece struct {
	ID          string  `json:"id" format:"uuid"`
	Kind        string  `json:"kind" enum:"count,list,milestone,progress,pin"`
	StatusID    *string `json:"status_id,omitempty" format:"uuid" doc:"count and list: the status shown. Absent is the tickets with no status."`
	MilestoneID *string `json:"milestone_id,omitempty" format:"uuid" doc:"milestone and progress: the milestone shown. Absent is the project's current milestone."`
	Pin         *Pin    `json:"pin,omitempty" doc:"pin: what is pinned."`
}

// Box is one project on the dashboard.
type Box struct {
	ProjectID string  `json:"project_id" format:"uuid"`
	Hue       string  `json:"hue" doc:"A colour name: slate, blue, teal, green, amber, clay, rust or violet."`
	Symbol    string  `json:"symbol" doc:"The icon beside the project's name, an SF Symbol name."`
	Pieces    []Piece `json:"pieces" nullable:"false"`
}

// Room is how many cells of the box are free.
func (b Box) Room() int {
	used := 0
	for _, p := range b.Pieces {
		used += cells[p.Kind]
	}

	return Capacity - used
}

// The changes there are.
const (
	AddProject    = "add_project"
	SetProject    = "set_project"
	MoveProject   = "move_project"
	RemoveProject = "remove_project"
	AddPiece      = "add_piece"
	SetPiece      = "set_piece"
	MovePiece     = "move_piece"
	RemovePiece   = "remove_piece"
)

// Change is one edit. Which members it reads depends on Do; the rest are ignored.
type Change struct {
	Do              string  `json:"do" enum:"add_project,set_project,move_project,remove_project,add_piece,set_piece,move_piece,remove_piece"`
	ProjectID       string  `json:"project_id,omitempty" format:"uuid" doc:"Every *_project change, and add_piece."`
	Hue             string  `json:"hue,omitempty" doc:"add_project (omit for the least used) and set_project (omit to keep)."`
	Symbol          string  `json:"symbol,omitempty" doc:"add_project (omit for a folder) and set_project (omit to keep)."`
	Pieces          []Piece `json:"pieces,omitempty" doc:"add_project: what the box starts with."`
	BeforeProjectID string  `json:"before_project_id,omitempty" format:"uuid" doc:"move_project: the project it goes in front of. Omit for the end."`
	PieceID         string  `json:"piece_id,omitempty" format:"uuid" doc:"move_piece and remove_piece."`
	Piece           *Piece  `json:"piece,omitempty" doc:"add_piece, with an id the caller makes; and set_piece, which replaces the piece of that id where it is."`
	Position        *int    `json:"position,omitempty" minimum:"0" doc:"add_project, add_piece and move_piece: the place it takes, counted from 0. Omit for the end."`
}

func clone(boxes []Box) []Box {
	out := make([]Box, len(boxes))
	for i, b := range boxes {
		out[i] = b
		out[i].Pieces = append(make([]Piece, 0, len(b.Pieces)), b.Pieces...)
	}

	return out
}

func boxAt(boxes []Box, projectID string) int {
	return slices.IndexFunc(boxes, func(b Box) bool { return strings.EqualFold(b.ProjectID, projectID) })
}

func pieceAt(boxes []Box, id string) (box, piece int) {
	for i, b := range boxes {
		if j := slices.IndexFunc(b.Pieces, func(p Piece) bool { return strings.EqualFold(p.ID, id) }); j >= 0 {
			return i, j
		}
	}

	return -1, -1
}

// Find is the box and the piece with this piece id.
func Find(boxes []Box, pieceID string) (Box, Piece, bool) {
	i, j := pieceAt(boxes, pieceID)
	if i < 0 {
		return Box{}, Piece{}, false
	}

	return boxes[i], boxes[i].Pieces[j], true
}

// After is boxes with c made, or as they were when it does not apply. boxes is not touched.
func After(boxes []Box, c Change) []Box {
	next, _ := apply(clone(boxes), c)

	return next
}

// place is where a wanted position lands among n things: the end when there is none, or
// when there are fewer things than the caller thought.
func place(want *int, n int) int {
	if want == nil || *want > n {
		return n
	}

	return max(*want, 0)
}

// NextHue is the colour the fewest boxes have, so neighbours differ.
func NextHue(boxes []Box) string {
	used := map[string]int{}
	for _, b := range boxes {
		used[b.Hue]++
	}

	best := hueOrder[0]
	for _, h := range hueOrder[1:] {
		if used[h] < used[best] {
			best = h
		}
	}

	return best
}

/*
┌─ dashboard ─────────────────────────────────────
│  makes one change to a layout, in place
├─ in ────────────────────────────────────────────
│      boxes    []Box     the caller's own copy
│      c        Change
├─ out ───────────────────────────────────────────
│      []Box    unchanged when there is an error
│      error    *Invalid · Err…
├─ example ───────────────────────────────────────
│      add_piece to a box with a list, a progress and two counts  →  ErrBoxFull
*/
func apply(boxes []Box, c Change) ([]Box, error) {
	switch c.Do {
	case AddProject:
		return addBox(boxes, c)

	case SetProject:
		i := boxAt(boxes, c.ProjectID)
		if i < 0 {
			return boxes, ErrBoxNotFound
		}

		h, symbol := boxes[i].Hue, boxes[i].Symbol
		if c.Hue != "" {
			h = c.Hue
		}
		if c.Symbol != "" {
			symbol = c.Symbol
		}
		if err := checkLook(h, symbol); err != nil {
			return boxes, err
		}
		boxes[i].Hue, boxes[i].Symbol = h, symbol

		return boxes, nil

	case MoveProject:
		i := boxAt(boxes, c.ProjectID)
		if i < 0 {
			return boxes, ErrBoxNotFound
		}
		if strings.EqualFold(c.BeforeProjectID, c.ProjectID) {
			return boxes, nil
		}
		if c.BeforeProjectID != "" && boxAt(boxes, c.BeforeProjectID) < 0 {
			return boxes, ErrBoxNotFound
		}

		b := boxes[i]
		boxes = slices.Delete(boxes, i, i+1)
		to := len(boxes)
		if c.BeforeProjectID != "" {
			to = boxAt(boxes, c.BeforeProjectID)
		}

		return slices.Insert(boxes, to, b), nil

	case RemoveProject:
		i := boxAt(boxes, c.ProjectID)
		if i < 0 {
			return boxes, ErrBoxNotFound
		}

		return slices.Delete(boxes, i, i+1), nil

	case AddPiece:
		i := boxAt(boxes, c.ProjectID)
		if i < 0 {
			return boxes, ErrBoxNotFound
		}
		p, err := checkPiece(c.Piece)
		if err != nil {
			return boxes, err
		}
		if at, _ := pieceAt(boxes, p.ID); at >= 0 {
			return boxes, ErrPieceExists
		}
		if cells[p.Kind] > boxes[i].Room() {
			return boxes, ErrBoxFull
		}
		boxes[i].Pieces = slices.Insert(boxes[i].Pieces, place(c.Position, len(boxes[i].Pieces)), p)

		return boxes, nil

	case SetPiece:
		p, err := checkPiece(c.Piece)
		if err != nil {
			return boxes, err
		}
		i, j := pieceAt(boxes, p.ID)
		if i < 0 {
			return boxes, ErrPieceNotFound
		}
		if cells[p.Kind]-cells[boxes[i].Pieces[j].Kind] > boxes[i].Room() {
			return boxes, ErrBoxFull
		}
		boxes[i].Pieces[j] = p

		return boxes, nil

	case MovePiece:
		i, j := pieceAt(boxes, c.PieceID)
		if i < 0 {
			return boxes, ErrPieceNotFound
		}
		p := boxes[i].Pieces[j]
		rest := slices.Delete(boxes[i].Pieces, j, j+1)
		boxes[i].Pieces = slices.Insert(rest, place(c.Position, len(rest)), p)

		return boxes, nil

	case RemovePiece:
		i, j := pieceAt(boxes, c.PieceID)
		if i < 0 {
			return boxes, ErrPieceNotFound
		}
		boxes[i].Pieces = slices.Delete(boxes[i].Pieces, j, j+1)

		return boxes, nil
	}

	return boxes, &Invalid{Field: "do", Reason: fmt.Sprintf("%q is not a change", c.Do)}
}

func addBox(boxes []Box, c Change) ([]Box, error) {
	if !uuidText.MatchString(c.ProjectID) {
		return boxes, &Invalid{Field: "project_id", Reason: "must be a uuid"}
	}
	if boxAt(boxes, c.ProjectID) >= 0 {
		return boxes, ErrBoxExists
	}
	if len(boxes) >= MaxBoxes {
		return boxes, ErrTooManyBoxes
	}

	b := Box{ProjectID: strings.ToLower(c.ProjectID), Hue: c.Hue, Symbol: c.Symbol, Pieces: []Piece{}}
	if b.Hue == "" {
		b.Hue = NextHue(boxes)
	}
	if b.Symbol == "" {
		b.Symbol = Icons[0]
	}
	if err := checkLook(b.Hue, b.Symbol); err != nil {
		return boxes, err
	}

	for i := range c.Pieces {
		p, err := checkPiece(&c.Pieces[i])
		if err != nil {
			return boxes, err
		}
		if at, _ := pieceAt(append(slices.Clone(boxes), b), p.ID); at >= 0 {
			return boxes, ErrPieceExists
		}
		if cells[p.Kind] > b.Room() {
			return boxes, ErrBoxFull
		}
		b.Pieces = append(b.Pieces, p)
	}

	return slices.Insert(boxes, place(c.Position, len(boxes)), b), nil
}

func checkLook(h, symbol string) error {
	if !slices.Contains(hue.Names, h) {
		return &Invalid{Field: "hue", Reason: "must be one of " + strings.Join(hue.Names, ", ")}
	}
	if !slices.Contains(Icons, symbol) {
		return &Invalid{Field: "symbol", Reason: "must be one of " + strings.Join(Icons, ", ")}
	}

	return nil
}

var uuidText = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// IsID is whether s could be an id at all. Everything here is a uuid.
func IsID(s string) bool { return uuidText.MatchString(s) }

// checkPiece is the piece as it is stored: ids lower-case, and only the members its kind
// reads, so a status left on a milestone piece is not kept.
func checkPiece(in *Piece) (Piece, error) {
	if in == nil {
		return Piece{}, &Invalid{Field: "piece", Reason: "is required"}
	}
	if !uuidText.MatchString(in.ID) {
		return Piece{}, &Invalid{Field: "piece.id", Reason: "must be a uuid"}
	}
	if cells[in.Kind] == 0 {
		return Piece{}, &Invalid{Field: "piece.kind", Reason: "must be one of count, list, milestone, progress, pin"}
	}

	ref := func(field string, id *string) (*string, error) {
		if id == nil || *id == "" {
			return nil, nil
		}
		if !uuidText.MatchString(*id) {
			return nil, &Invalid{Field: field, Reason: "must be a uuid"}
		}
		low := strings.ToLower(*id)

		return &low, nil
	}

	out := Piece{ID: strings.ToLower(in.ID), Kind: in.Kind}
	var err error

	switch in.Kind {
	case Count, List:
		out.StatusID, err = ref("piece.status_id", in.StatusID)
	case Milestone, Progress:
		out.MilestoneID, err = ref("piece.milestone_id", in.MilestoneID)
	case PinKind:
		out.Pin, err = checkPin(in.Pin)
	}

	return out, err
}

func checkPin(in *Pin) (*Pin, error) {
	if in == nil {
		return nil, &Invalid{Field: "piece.pin", Reason: "is required for a pin"}
	}
	if !slices.Contains(PinTypes, in.Type) {
		return nil, &Invalid{Field: "piece.pin.type", Reason: "must be one of " + strings.Join(PinTypes, ", ")}
	}
	if in.Type != PinLink {
		if !uuidText.MatchString(in.ID) {
			return nil, &Invalid{Field: "piece.pin.id", Reason: "must be a uuid"}
		}

		return &Pin{Type: in.Type, ID: strings.ToLower(in.ID)}, nil
	}

	if utf8.RuneCountInString(in.Title) > maxTitle {
		return nil, &Invalid{Field: "piece.pin.title", Reason: "must be at most 200 characters"}
	}
	if err := checkURL(in.URL); err != nil {
		return nil, err
	}

	return &Pin{Type: PinLink, Title: in.Title, URL: in.URL}, nil
}

// checkURL allows the web and the sibling apps. Anything else (javascript:, file:) would
// be opened on the person's machine by one click on a tile an agent made.
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err == nil && len(s) <= maxURL {
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			if u.Host != "" {
				return nil
			}
		case "laminarview", "laminarmap":
			return nil
		}
	}

	return &Invalid{Field: "piece.pin.url", Reason: "must be an http, https, laminarview or laminarmap address"}
}
