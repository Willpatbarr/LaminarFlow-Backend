package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/search"
)

// LAM-100. The search endpoint end to end: every source is found through the live write
// paths, ranking and snippets, scope, validation, and a rebuild agreeing with the live
// index.

type searchHitWire struct {
	Type       string  `json:"type"`
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Snippet    string  `json:"snippet"`
	FieldLabel *string `json:"field_label"`
	ParentType *string `json:"parent_type"`
	ParentID   *string `json:"parent_id"`
	Score      float64 `json:"score"`
}

func (f feed) search(t *testing.T, cookie string, body map[string]any) []searchHitWire {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/search/list", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("search %v: status %d - %.300s", body, rec.Code, rec.Body)
	}
	var out struct {
		Items []searchHitWire `json:"items"`
	}
	decode(t, rec, &out)

	return out.Items
}

func (f feed) ticketWith(t *testing.T, title, description string) ticketWire {
	t.Helper()

	rec := call(t, f.mux, http.MethodPost, V1+"/tickets", map[string]any{
		"project_id": f.project.ID, "title": title, "description": description, "status_id": nil, "assignee_id": nil,
	}, f.willC)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create ticket: status %d, body %s", rec.Code, rec.Body)
	}
	var out ticketWire
	decode(t, rec, &out)

	return out
}

func ids(hits []searchHitWire) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.Type + ":" + h.ID
	}

	return out
}

func TestSearchRequiresACaller(t *testing.T) {
	f := newFeed(t)

	if rec := call(t, f.mux, http.MethodPost, V1+"/search/list", map[string]any{"q": "x"}, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("search without a caller: status %d, want 401", rec.Code)
	}
}

func TestSearchFindsEverySourceByItsOwnText(t *testing.T) {
	f := newFeed(t)

	tk := f.ticketWith(t, "Reconcile ledger totals", "")
	normal := f.document(t, f.willC, map[string]any{
		"title": "Onboarding", "type": "normal", "body": map[string]any{"content": "Remember to provision the gizmo first"},
	})
	typeID, fields := f.aspectType(t, f.willC, "Summary", "Owner")
	aspect := f.document(t, f.willC, map[string]any{
		"title": "Billing service", "type": "aspect", "aspect_type_id": typeID,
		"body": map[string]any{fields[1]: "Marguerite Okonkwo"},
	})

	for _, tc := range []struct {
		name, q, wantType, wantID string
		wantLabel                 string
	}{
		{"ticket by title", "ledger", "ticket", tk.ID, ""},
		{"document by body text", "gizmo", "document", normal.ID, ""},
		{"document by title", "onboarding", "document", normal.ID, ""},
		{"aspect document by a field value", "marguerite", "document", aspect.ID, "Owner"},
		{"project by name", "core", "project", f.project.ID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := f.search(t, f.willC, map[string]any{"q": tc.q})
			if len(hits) == 0 {
				t.Fatalf("q=%q found nothing", tc.q)
			}
			h := hits[0]
			if h.Type != tc.wantType || h.ID != tc.wantID {
				t.Fatalf("q=%q first hit = %s:%s, want %s:%s (all: %v)", tc.q, h.Type, h.ID, tc.wantType, tc.wantID, ids(hits))
			}
			switch {
			case tc.wantLabel == "" && h.FieldLabel != nil && tc.wantType != "document":
				t.Errorf("field_label = %q, want null for a %s", *h.FieldLabel, tc.wantType)
			case tc.wantLabel != "" && (h.FieldLabel == nil || *h.FieldLabel != tc.wantLabel):
				t.Errorf("field_label = %v, want %q", h.FieldLabel, tc.wantLabel)
			}
		})
	}
}

func TestSearchTypeFilterAndLimit(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Pelican alpha", "")
	f.ticketWith(t, "Pelican beta", "")
	doc := f.document(t, f.willC, map[string]any{
		"title": "Pelican notes", "type": "normal", "body": map[string]any{"content": "birds"},
	})

	if got := f.search(t, f.willC, map[string]any{"q": "pelican"}); len(got) != 3 {
		t.Fatalf("unfiltered = %v, want 3", ids(got))
	}

	docs := f.search(t, f.willC, map[string]any{"q": "pelican", "type": "document"})
	if len(docs) != 1 || docs[0].ID != doc.ID {
		t.Errorf("type=document = %v, want only %s", ids(docs), doc.ID)
	}

	if got := f.search(t, f.willC, map[string]any{"q": "pelican", "limit": 2}); len(got) != 2 {
		t.Errorf("limit 2 returned %d", len(got))
	}
}

func TestSearchRanksATitleMatchAboveABodyMatch(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Unrelated", "the zebra is mentioned only in the description")
	titled := f.ticketWith(t, "Zebra crossing", "")

	hits := f.search(t, f.willC, map[string]any{"q": "zebra"})
	if len(hits) != 2 {
		t.Fatalf("hits = %v, want 2", ids(hits))
	}
	if hits[0].ID != titled.ID {
		t.Errorf("first = %s, want the title match %s", hits[0].ID, titled.ID)
	}
	if hits[0].Score <= hits[1].Score {
		t.Errorf("scores %v then %v, want strictly descending", hits[0].Score, hits[1].Score)
	}
}

func TestSearchSnippetsAreEscapedAndMarked(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Markup", `1 < 2 && 4 > 3 and "the" quokka`)

	hits := f.search(t, f.willC, map[string]any{"q": "quokka"})
	if len(hits) != 1 {
		t.Fatalf("hits = %v", ids(hits))
	}

	s := hits[0].Snippet
	if strings.Contains(s, "< 2") || strings.Contains(s, "> 3") || strings.Contains(s, "&& ") {
		t.Errorf("snippet carries unescaped characters: %q", s)
	}
	if !strings.Contains(s, "&lt; 2") || !strings.Contains(s, "&amp;&amp;") || !strings.Contains(s, "&gt; 3") {
		t.Errorf("snippet = %q, want the content escaped", s)
	}
	if !strings.Contains(s, "<mark>quokka</mark>") {
		t.Errorf("snippet = %q, want <mark>quokka</mark>", s)
	}
}

func TestSearchDoesNotReturnArchivedOrOtherWorkspacesRows(t *testing.T) {
	f := newFeed(t)

	archived := f.ticketWith(t, "Narwhal archived", "")
	f.ticketWith(t, "Narwhal live", "")

	if rec := call(t, f.mux, http.MethodDelete, V1+"/tickets/"+archived.ID, nil, f.willC); rec.Code >= 300 {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body)
	}

	hits := f.search(t, f.willC, map[string]any{"q": "narwhal"})
	if len(hits) != 1 || hits[0].Title != "Narwhal live" {
		t.Errorf("hits = %+v, want only the live ticket", hits)
	}

	// Carol is in another workspace and sees none of it, projects included.
	if got := f.search(t, f.carolC, map[string]any{"q": "narwhal"}); len(got) != 0 {
		t.Errorf("another workspace found %v", ids(got))
	}
	if got := f.search(t, f.carolC, map[string]any{"q": "core"}); len(got) != 0 {
		t.Errorf("another workspace found the project: %v", ids(got))
	}
}

func TestSearchRejectsABadQuery(t *testing.T) {
	f := newFeed(t)

	for _, tc := range []struct {
		name string
		body map[string]any
		loc  string
	}{
		{"empty q", map[string]any{"q": ""}, "body.q"},
		{"blank q", map[string]any{"q": "   \t"}, "body.q"},
		{"missing q", map[string]any{}, "body"},
		{"q over 200 characters", map[string]any{"q": strings.Repeat("a", 201)}, "body.q"},
		{"limit over the maximum", map[string]any{"q": "x", "limit": 51}, "body.limit"},
		{"limit zero", map[string]any{"q": "x", "limit": 0}, "body.limit"},
		{"unknown type", map[string]any{"q": "x", "type": "epic"}, "body.type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(t, f.mux, http.MethodPost, V1+"/search/list", tc.body, f.willC)
			wantDocProblem(t, rec, http.StatusUnprocessableEntity, "unprocessable_entity", tc.loc)
		})
	}

	// Syntax a person might type must never be a server error.
	for _, q := range []string{`"unclosed`, `a & | !b`, `-`, `the`, `'; DROP TABLE x; --`, `((`} {
		if rec := call(t, f.mux, http.MethodPost, V1+"/search/list", map[string]any{"q": q}, f.willC); rec.Code != http.StatusOK {
			t.Errorf("q=%q: status %d, want 200 - %.200s", q, rec.Code, rec.Body)
		}
	}
}

// The ticket's "a rebuild matches the live index", asserted through the endpoint: every
// source is written live, the answers are noted, the index is thrown away and rebuilt,
// and the same questions get the same answers.
func TestSearchAfterARebuildAnswersAsTheLiveIndexDid(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Heron migration", "moves the heron colony")
	typeID, fields := f.aspectType(t, f.willC, "Habitat")
	f.document(t, f.willC, map[string]any{
		"title": "Heron field guide", "type": "aspect", "aspect_type_id": typeID,
		"body": map[string]any{fields[0]: "wetlands near the heron rookery"},
	})

	live := f.search(t, f.willC, map[string]any{"q": "heron"})
	liveCore := f.search(t, f.willC, map[string]any{"q": "core"})
	if len(live) != 2 || len(liveCore) != 1 {
		t.Fatalf("live: %v / %v", ids(live), ids(liveCore))
	}

	if _, err := search.NewService(f.pool).Rebuild(testCtx(t)); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	for name, pair := range map[string][2][]searchHitWire{
		"heron": {live, f.search(t, f.willC, map[string]any{"q": "heron"})},
		"core":  {liveCore, f.search(t, f.willC, map[string]any{"q": "core"})},
	} {
		before, after := pair[0], pair[1]
		if len(before) != len(after) {
			t.Fatalf("%s: %v before, %v after", name, ids(before), ids(after))
		}
		for i := range before {
			if before[i].ID != after[i].ID || before[i].Snippet != after[i].Snippet ||
				before[i].Score != after[i].Score || before[i].Title != after[i].Title {
				t.Errorf("%s[%d]: %+v before, %+v after", name, i, before[i], after[i])
			}
		}
	}
}

// A new, title-only document is the commonest thing to jump to, and its body is empty.
func TestSearchFindsADocumentWithAnEmptyBodyByTitle(t *testing.T) {
	f := newFeed(t)

	doc := f.document(t, f.willC, map[string]any{"title": "Quarterly retrospective", "type": "normal", "body": map[string]any{}})

	check := func(when string) {
		hits := f.search(t, f.willC, map[string]any{"q": "retrospective", "type": "document"})
		if len(hits) != 1 || hits[0].ID != doc.ID || hits[0].FieldLabel != nil {
			t.Fatalf("%s: hits = %+v, want only %s with no field_label", when, hits, doc.ID)
		}
	}
	check("on create")

	if _, err := search.NewService(f.pool).Rebuild(testCtx(t)); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	check("after a rebuild")

	// Giving it a body swaps the title row for field rows; still one result.
	rec := call(t, f.mux, http.MethodPut, V1+"/documents/"+doc.ID, map[string]any{
		"title": "Quarterly retrospective", "type": "normal", "body": map[string]any{"content": "went well"},
	}, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	check("after the body was filled")
}

func TestSearchCommentHitsNameTheirParent(t *testing.T) {
	f := newFeed(t)

	tk := f.ticketWith(t, "Parent ticket", "")
	doc := f.document(t, f.willC, map[string]any{"title": "Parent doc", "type": "normal", "body": map[string]any{"content": "x"}})

	// There is no comment endpoint yet, so the rows are written the way the schema
	// tests do and indexed by a rebuild.
	for _, parent := range []string{"ticket_id", "document_id"} {
		id := tk.ID
		word := "ocelot"
		if parent == "document_id" {
			id, word = doc.ID, "lynx"
		}
		if _, err := f.pool.Exec(testCtx(t),
			`INSERT INTO comment (`+parent+`, body) VALUES ($1::uuid, $2)`, id, "spotted a "+word); err != nil {
			t.Fatalf("comment: %v", err)
		}
	}
	if _, err := search.NewService(f.pool).Rebuild(testCtx(t)); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	for word, want := range map[string][2]string{"ocelot": {"ticket", tk.ID}, "lynx": {"document", doc.ID}} {
		hits := f.search(t, f.willC, map[string]any{"q": word})
		if len(hits) != 1 || hits[0].Type != "comment" {
			t.Fatalf("%s: hits = %+v", word, hits)
		}
		if hits[0].ParentType == nil || *hits[0].ParentType != want[0] || hits[0].ParentID == nil || *hits[0].ParentID != want[1] {
			t.Errorf("%s: parent = %v/%v, want %s/%s", word, hits[0].ParentType, hits[0].ParentID, want[0], want[1])
		}
	}

	// Non-comment hits carry no parent.
	for _, h := range f.search(t, f.willC, map[string]any{"q": "parent"}) {
		if h.ParentType != nil || h.ParentID != nil {
			t.Errorf("%s hit has a parent: %+v", h.Type, h)
		}
	}
}

// LBE-64. A comment leaves search with the ticket or document it is on, and comes back
// with it, a rebuild made while the parent is archived included.
func TestSearchHidesCommentsOfAnArchivedParent(t *testing.T) {
	for _, tc := range []struct{ parent, path, word string }{
		{"ticket", "/tickets/", "besglacier"},
		{"document", "/documents/", "besmoraine"},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			f := newFeed(t)

			parents := map[string]string{
				"ticket":   f.ticketWith(t, "Parent ticket", "").ID,
				"document": f.document(t, f.willC, map[string]any{"title": "Parent doc", "type": "normal", "body": map[string]any{"content": "x"}}).ID,
			}
			// One comment on each: the other parent stays live, so its comment must stay found.
			for kind, id := range parents {
				f.comment(t, f.willC, map[string]any{kind + "_id": id, "body": "a " + tc.word + " comment"})
			}

			check := func(when string, want ...string) {
				t.Helper()
				hits := f.search(t, f.willC, map[string]any{"q": tc.word, "type": "comment"})
				got := map[string]bool{}
				for _, h := range hits {
					got[*h.ParentType] = true
				}
				if len(hits) != len(want) {
					t.Errorf("%s: comments found on %v, want %v", when, got, want)
				}
				for _, w := range want {
					if !got[w] {
						t.Errorf("%s: the comment on the %s is not found", when, w)
					}
				}
			}
			other := map[string]string{"ticket": "document", "document": "ticket"}[tc.parent]
			path := V1 + tc.path + parents[tc.parent]

			check("before", tc.parent, other)

			if rec := call(t, f.mux, http.MethodDelete, path, nil, f.willC); rec.Code != http.StatusNoContent {
				t.Fatalf("archive: %d %s", rec.Code, rec.Body)
			}
			check("archived", other)

			if _, err := search.NewService(f.pool).Rebuild(testCtx(t)); err != nil {
				t.Fatalf("rebuild: %v", err)
			}
			check("archived, after a rebuild", other)

			if rec := call(t, f.mux, http.MethodPost, path+"/unarchive", nil, f.willC); rec.Code != http.StatusNoContent {
				t.Fatalf("unarchive: %d %s", rec.Code, rec.Body)
			}
			check("unarchived", tc.parent, other)
		})
	}
}

// LAM-157. The last word typed matches as a prefix on every kind, and a whole-word match
// ranks above a prefix-only one.
func TestSearchMatchesThePrefixOfTheLastWordOnEveryKind(t *testing.T) {
	f := newFeed(t)

	tkTitle := f.ticketWith(t, "Ticketing overhaul", "")
	tkBody := f.ticketWith(t, "Unrelated one", "needs better phrasing in the footer")
	doc := f.document(t, f.willC, map[string]any{
		"title": "Style guide", "type": "normal", "body": map[string]any{"content": "Consistent phrasing matters"},
	})
	typeID, fields := f.aspectType(t, f.willC, "Summary", "Owner")
	aspect := f.document(t, f.willC, map[string]any{
		"title": "Billing service", "type": "aspect", "aspect_type_id": typeID,
		"body": map[string]any{fields[1]: "Marguerite Okonkwo"},
	})
	if _, err := f.pool.Exec(testCtx(t),
		`INSERT INTO comment (ticket_id, body) VALUES ($1::uuid, 'reworded the wombatology section')`, tkBody.ID); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if _, err := search.NewService(f.pool).Rebuild(testCtx(t)); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	for _, tc := range []struct {
		name, q, wantType, wantID string
	}{
		{"ticket title, stemmed word typed short", "tick", "ticket", tkTitle.ID},
		{"ticket title, most of the word", "ticketin", "ticket", tkTitle.ID},
		{"ticket description", "phrasin", "ticket", tkBody.ID},
		{"document field", "phrasin", "document", doc.ID},
		{"document title", "styl", "document", doc.ID},
		{"aspect field", "marguer", "document", aspect.ID},
		{"comment", "wombatol", "comment", ""},
		{"multi-word, last is a prefix", "better phrasin", "ticket", tkBody.ID},
		{"capitals", "PHRASIN", "ticket", tkBody.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := f.search(t, f.willC, map[string]any{"q": tc.q})
			found := false
			for _, h := range hits {
				if h.Type == tc.wantType && (tc.wantID == "" || h.ID == tc.wantID) {
					found = true
				}
			}
			if !found {
				t.Errorf("q=%q = %v, want a %s hit %s", tc.q, ids(hits), tc.wantType, tc.wantID)
			}
		})
	}

	// The snippet highlights what the prefix matched.
	hits := f.search(t, f.willC, map[string]any{"q": "phrasin", "type": "document"})
	if len(hits) != 1 || !strings.Contains(hits[0].Snippet, "<mark>phrasing</mark>") {
		t.Errorf("snippet = %+v, want <mark>phrasing</mark>", hits)
	}

	// An earlier word is not a prefix: it must match whole.
	if got := f.search(t, f.willC, map[string]any{"q": "bett phrasing"}); len(got) != 0 {
		t.Errorf("a non-last prefix matched: %v", ids(got))
	}
}

func TestSearchRanksWholeWordsAbovePrefixOnlyMatches(t *testing.T) {
	f := newFeed(t)

	prefixTitle := f.ticketWith(t, "Zebrafish census", "")
	wholeBody := f.ticketWith(t, "Unrelated", "a lone zebra wandered in")
	wholeTitle := f.ticketWith(t, "Zebra crossing", "")

	hits := f.search(t, f.willC, map[string]any{"q": "zebra"})
	want := []string{wholeTitle.ID, wholeBody.ID, prefixTitle.ID}
	if len(hits) != 3 {
		t.Fatalf("hits = %v, want 3", ids(hits))
	}
	for i, id := range want {
		if hits[i].ID != id {
			t.Fatalf("order = %v, want whole title, whole body, prefix-only title (%v)", ids(hits), want)
		}
	}
	if hits[1].Score <= hits[2].Score {
		t.Errorf("whole-word body score %v not above prefix-only title score %v", hits[1].Score, hits[2].Score)
	}
}

func TestSearchTreatsOperatorCharactersAsText(t *testing.T) {
	f := newFeed(t)

	tk := f.ticketWith(t, "Quokka sighting", "")
	f.ticketWith(t, "Other", "nothing here")

	for _, q := range []string{
		"quokka&", "quokka|x", "!quokka", "(quokka)", "quokka:*", "quokka'", "quok:*", "'quok'", "&|!():*'",
		"quokka & | ! ( ) : * '", "x') | ('", "quokka <-> sighting", "\\", "quo\\kka", "\"quokka", "-", "or",
	} {
		rec := call(t, f.mux, http.MethodPost, V1+"/search/list", map[string]any{"q": q}, f.willC)
		if rec.Code != http.StatusOK {
			t.Errorf("q=%q: status %d %.200s", q, rec.Code, rec.Body)
		}
	}

	// The operators are separators, not syntax: they neither widen nor break the match.
	for _, q := range []string{"quokka:*", "!quok", "(quok)", "'quokka'", "quokka & sighting"} {
		hits := f.search(t, f.willC, map[string]any{"q": q})
		if len(hits) != 1 || hits[0].ID != tk.ID {
			t.Errorf("q=%q = %v, want only %s", q, ids(hits), tk.ID)
		}
	}
	if got := f.search(t, f.willC, map[string]any{"q": "quokka | nothing"}); len(got) != 0 {
		t.Errorf(`"quokka | nothing" = %v: | must not act as OR`, ids(got))
	}
}

// Web-search syntax keeps its meaning and gets no prefix matching.
func TestSearchWebSyntaxIsNotPrefixMatched(t *testing.T) {
	f := newFeed(t)

	f.ticketWith(t, "Pelican alpha", "")

	if got := f.search(t, f.willC, map[string]any{"q": `"pelic"`}); len(got) != 0 {
		t.Errorf("a quoted fragment matched as a prefix: %v", ids(got))
	}
	if got := f.search(t, f.willC, map[string]any{"q": "pelican -alpha"}); len(got) != 0 {
		t.Errorf("-minus ignored: %v", ids(got))
	}
}

// LBE-70. A renamed project is found by its new name and no longer by its old one.
func TestSearchFindsARenamedProjectByItsNewName(t *testing.T) {
	f := newFeed(t)

	rec := call(t, f.mux, http.MethodPut, V1+"/projects/"+f.project.ID, map[string]any{"name": "Florbproj"}, f.willC)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename: status %d - %.300s", rec.Code, rec.Body)
	}

	hits := f.search(t, f.willC, map[string]any{"q": "florbproj"})
	if len(hits) != 1 || hits[0].Type != "project" || hits[0].ID != f.project.ID || hits[0].Title != "Florbproj" {
		t.Errorf("the new name found %+v, want the project, titled Florbproj", hits)
	}
	for _, h := range f.search(t, f.willC, map[string]any{"q": "core"}) {
		if h.Type == "project" && h.ID == f.project.ID {
			t.Errorf("the old name still finds the project: %+v", h)
		}
	}
}
