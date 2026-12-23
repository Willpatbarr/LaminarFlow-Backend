/*
╔═ stale.go ════════════════════════════════════════════════════════════════════════════
║  comment · approvals that go stale when the reviewed text changes
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      StaleReasonText      const
║      ChangedRunes         func
║      Service.StaleReviews document.Reaction
║      Service.ReviewByID   func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  registered with document.Service.OnWrite; ReviewByID to announce
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package comment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/search"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/setting"

	"github.com/jackc/pgx/v5"
)

// StaleReasonText is what comment.stale_reason holds once a document write invalidated an
// approval. The only reason there is; the column is text so another can be added without a
// migration.
const StaleReasonText = "anchored text changed"

// ChangedRunes counts the characters that differ between two texts, in runes: the longer
// length less the common prefix less the common suffix (the suffix is measured on what the
// prefix left, so the two never overlap). A single typo is 1 whatever the length; replacing
// a sentence is about its length. It is a size, not an edit distance: a move counts as the
// whole stretch between the old and new place.
func ChangedRunes(before, after string) int {
	b, a := []rune(before), []rune(after)

	prefix := 0
	for prefix < len(b) && prefix < len(a) && b[prefix] == a[prefix] {
		prefix++
	}

	suffix := 0
	for suffix < len(b)-prefix && suffix < len(a)-prefix && b[len(b)-1-suffix] == a[len(a)-1-suffix] {
		suffix++
	}

	return max(len(b), len(a)) - prefix - suffix
}

// isStale is the whole rule: the changed characters exceed percent of the length of the text
// as it was reviewed. Integer arithmetic, so there is no rounding to argue about. An empty
// before (a caret, or a range past a short field) goes stale as soon as the same range holds
// anything; a caret's own range is empty on both sides and never does.
func isStale(before, after string, percent int) bool {
	return ChangedRunes(before, after)*100 > percent*len([]rune(before))
}

// slice is value[start:end] in runes, clamped to the text: a field that has shrunk below the
// range yields what is left of it, which is itself a change the rule sees.
func slice(text string, start, end int) string {
	r := []rune(text)
	start = min(start, len(r))
	end = min(max(end, start), len(r))

	return string(r[start:end])
}

// threshold is review.stale_threshold_percent for the workspace, or the default when unset or
// unusable (a stored value that no longer validates must not stop documents being saved).
func threshold(ctx context.Context, tx pgx.Tx, workspaceID string) (int, error) {
	raw, err := setting.Workspace(ctx, tx, workspaceID, setting.ReviewStaleThresholdPercent)
	if errors.Is(err, setting.ErrNotSet) {
		return setting.DefaultReviewStaleThresholdPercent, nil
	}
	if err != nil {
		return 0, err
	}

	var pct int
	if json.Unmarshal(raw, &pct) != nil || pct < 0 || pct > 100 {
		return setting.DefaultReviewStaleThresholdPercent, nil
	}

	return pct, nil
}

/*
┌─ comment ───────────────────────────────────────
│  sends approved review requests back to pending when their text changed
├─ in ────────────────────────────────────────────
│      ctx    context.Context
│      tx      pgx.Tx               the document write's transaction
│      c       document.Change
├─ out ───────────────────────────────────────────
│      []string                     ids of the requests sent back to pending
│      error
*/

// StaleReviews is a document.Reaction; register it with document.Service.OnWrite. For each
// approved review request on the document, the anchored text is the field's stored Markdown
// (body[field_id], or body["content"] when field_id is null) sliced by region_start and
// region_end, before and after the write. If ChangedRunes of the two
// exceeds the threshold percent of the before length, the request becomes pending with
// stale_reason set, in the write's transaction. Before the rule, every anchored comment on the
// document (any status, plain comments too) has its offsets moved with its words (track,
// LFW-100), so the after slice is read where the words now are and an edit above a request
// does not make it stale.
//
// Only approved requests can go stale. A pending or changes_requested request has no approval
// to invalidate.
//
// LAM-136: when c.Conversion is set (a normal document became an aspect), every review request
// anchored to ContentKey, whatever its status, is first pointed at the field the text moved to
// (same offsets) or, if the text was not moved as is, at wherever its anchor_text is found in the
// new fields (new offsets); one that cannot be found is left alone. Plain comments have no approval, so they are only re-pointed. A re-anchored approval
// compares the moved text, so the conversion alone does not make it stale. The returned ids
// include the re-anchored requests, which the caller announces as review_request.updated.
func (s *Service) StaleReviews(ctx context.Context, tx pgx.Tx, c document.Change) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT id::text, field_id::text, region_start, region_end, COALESCE(review_status, ''), COALESCE(anchor_text, '')
		   FROM comment
		  WHERE document_id = $1::uuid AND region_start IS NOT NULL
		  ORDER BY created_at, id FOR UPDATE`, c.DocumentID)
	if err != nil {
		return nil, fmt.Errorf("comment: reviews: %w", err)
	}

	type anchor struct {
		id          string
		fieldID     *string
		start, end  int
		hasRegion   bool
		approved    bool
		review      bool // a review request, not a plain comment
		anchorText  string
		before, aft string // body keys the text was read from before and after the write

		// beforeStart and beforeEnd are the offsets the text is read at before the write:
		// start and end, unless the request was moved back into ContentKey (LBE-76).
		beforeStart, beforeEnd int

		// repointed is set when a conversion rule above already moved it this write.
		repointed bool
	}
	var reviews []anchor
	for rows.Next() {
		var (
			a      anchor
			start  *int
			end    *int
			status string
		)
		if err := rows.Scan(&a.id, &a.fieldID, &start, &end, &status, &a.anchorText); err != nil {
			rows.Close()
			return nil, fmt.Errorf("comment: reviews scan: %w", err)
		}
		a.before = document.ContentKey
		if a.fieldID != nil {
			a.before = *a.fieldID
		}
		a.aft = a.before
		if start != nil && end != nil {
			a.start, a.end, a.hasRegion = *start, *end, true
		}
		a.beforeStart, a.beforeEnd = a.start, a.end
		a.approved = status == "approved"
		a.review = status != ""
		reviews = append(reviews, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("comment: reviews rows: %w", err)
	}

	var changed []string

	// LAM-136: the document became an aspect, so what anchored into ContentKey follows the text
	// into its field, in this transaction. Open and decided requests alike; the status is not
	// touched. Plain comments (review_status null) are re-pointed the same way.
	if c.Conversion != nil {
		for i := range reviews {
			a := &reviews[i]
			if a.fieldID != nil || !a.hasRegion {
				continue
			}
			field, start, end, ok := reanchor(c, a.start, a.end, a.anchorText)
			if !ok {
				continue
			}
			if _, err := tx.Exec(ctx,
				`UPDATE comment SET field_id = $2::uuid, region_start = $3, region_end = $4, updated_at = now()
				  WHERE id = $1::uuid`, a.id, field, start, end); err != nil {
				return nil, fmt.Errorf("comment: re-anchor review: %w", err)
			}
			a.aft, a.start, a.end, a.repointed = field, start, end, true
			changed = append(changed, a.id)
		}
	}

	// LBE-76: on a normal document a request anchors into ContentKey with field_id null. One
	// that still names a field was anchored while the document was an aspect, and this write
	// made it normal again (or an earlier one did, before this rule existed): it follows the
	// text back into ContentKey, in this transaction, whatever its status.
	if c.Type == document.TypeNormal {
		for i := range reviews {
			a := &reviews[i]
			if a.fieldID == nil || !a.hasRegion {
				continue
			}
			if _, ok := c.Before[a.before]; !ok {
				a.before = document.ContentKey
			}
			start, end := backToContent(c, a.before, a.start, a.end, a.anchorText)
			if _, err := tx.Exec(ctx,
				`UPDATE comment SET field_id = NULL, region_start = $2, region_end = $3, updated_at = now()
				  WHERE id = $1::uuid`, a.id, start, end); err != nil {
				return nil, fmt.Errorf("comment: re-anchor review to content: %w", err)
			}
			a.aft, a.start, a.end, a.repointed = document.ContentKey, start, end, true
			changed = append(changed, a.id)
		}
	}

	// LFW-100: an edit elsewhere in the field moves every range with its words, so an edit above
	// a request no longer leaves it pointing at other text (and its approval stale). Requests of
	// any status and plain comments alike; the stale rule below then compares the text at the
	// old offsets before the write with the text at the new ones after it.
	diffs := map[string]fieldDiff{}
	for i := range reviews {
		a := &reviews[i]
		if a.repointed || !a.hasRegion || a.before != a.aft {
			continue
		}
		d, ok := diffs[a.before]
		if !ok {
			d = diffOf(storedText(c.Before[a.before]), storedText(c.After[a.aft]))
			diffs[a.before] = d
		}
		start, end := d.track(a.start, a.end)
		if start == a.start && end == a.end {
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE comment SET region_start = $2, region_end = $3, updated_at = now()
			  WHERE id = $1::uuid`, a.id, start, end); err != nil {
			return nil, fmt.Errorf("comment: move anchor: %w", err)
		}
		a.start, a.end = start, end
		// A plain comment that only moved is not announced: no client reads a plain
		// comment's offsets live, and a save above 200 of them would send 200 frames. A
		// reader gets the new offsets with the comment (LFW-100 review).
		if a.review {
			changed = append(changed, a.id)
		}
	}

	var approved []anchor
	for _, a := range reviews {
		if a.approved && a.hasRegion {
			approved = append(approved, a)
		}
	}
	if len(approved) == 0 {
		return changed, nil
	}

	percent, err := threshold(ctx, tx, c.WorkspaceID)
	if err != nil {
		return nil, err
	}

	for _, a := range approved {
		if a.aft != a.before && c.Conversion != nil && c.Conversion.MovedTo == "" {
			// Re-anchored by search: the same text by construction, so nothing went stale.
			continue
		}
		// Sliced from the stored Markdown, which is what the offsets count (LBE-78).
		before := slice(storedText(c.Before[a.before]), a.beforeStart, a.beforeEnd)
		after := slice(storedText(c.After[a.aft]), a.start, a.end)
		if !isStale(before, after, percent) {
			continue
		}

		if _, err := tx.Exec(ctx,
			`UPDATE comment SET review_status = 'pending', stale_reason = $2, updated_at = now()
			  WHERE id = $1::uuid`, a.id, StaleReasonText); err != nil {
			return nil, fmt.Errorf("comment: stale review: %w", err)
		}
		if !slices.Contains(changed, a.id) {
			changed = append(changed, a.id)
		}
	}

	return changed, nil
}

// fieldDiff is one field's text before and after a write, with the edit between them: the
// stretch between the common prefix and the common suffix, as ChangedRunes measures it. It is
// worked out once per field and write, however many anchors the field has. In code points.
type fieldDiff struct {
	before, after  string
	b              []rune
	lenA           int
	prefix, suffix int
}

func diffOf(before, after string) fieldDiff {
	b, a := []rune(before), []rune(after)
	d := fieldDiff{before: before, after: after, b: b, lenA: len(a)}
	for d.prefix < len(b) && d.prefix < len(a) && b[d.prefix] == a[d.prefix] {
		d.prefix++
	}
	for d.suffix < len(b)-d.prefix && d.suffix < len(a)-d.prefix && b[len(b)-1-d.suffix] == a[len(a)-1-d.suffix] {
		d.suffix++
	}

	return d
}

// track says where the range start..end of before sits in after (LFW-100). A range wholly
// before the edit keeps its offsets; one wholly after it moves by the change in length.
//
// A range the edit touches is followed only when that is certain to be the same words, and
// otherwise kept where it was, so the stale rule compares what is there now: an approval must
// never follow a copy of its words that was already somewhere else (LFW-100 review). The old
// words must occur as many times after the write as before it (no copy lost or gained), and
// the copy that was the range must be found again by its place in that order; that copy must
// also overlap the edit, since a match wholly inside the unchanged prefix or suffix was there
// already. A rewrite of the words, with another copy left elsewhere, so goes stale. An empty
// range (a caret) the edit touches stays where it is.
func track(before, after string, start, end int) (int, int) {
	return diffOf(before, after).track(start, end)
}

func (d fieldDiff) track(start, end int) (int, int) {
	if d.before == d.after {
		return start, end
	}
	lenB := len(d.b)

	switch {
	case end <= d.prefix:
		return start, end
	case start >= lenB-d.suffix:
		delta := d.lenA - lenB
		return start + delta, end + delta
	}

	if start >= end || end > lenB {
		return start, end
	}
	needle := string(d.b[start:end])
	was := occurrences(d.before, needle)
	now := occurrences(d.after, needle)
	if len(was) != len(now) {
		return start, end
	}
	nth := slices.Index(was, start)
	if nth < 0 {
		return start, end
	}
	at, n := now[nth], end-start
	if at+n <= d.prefix || at >= d.lenA-d.suffix {
		return start, end
	}

	return at, at + n
}

// occurrences is every rune offset at which needle starts in hay, overlapping ones included.
// One strings.Index pass over the bytes, counting runes as it goes: no string per position.
func occurrences(hay, needle string) []int {
	var out []int
	runes, from := 0, 0
	for {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return out
		}
		runes += utf8.RuneCountInString(hay[from : from+i])
		out = append(out, runes)
		// On past the first rune of the match, so an overlapping copy is still seen.
		_, size := utf8.DecodeRuneInString(hay[from+i:])
		from += i + size
		runes++
	}
}

// reanchor says where a request that anchored into ContentKey points once the document is an
// aspect. When the text moved to a field it is that field at the same offsets (the text moved
// unchanged); otherwise the stored anchor_text is searched for in the fields in type order and
// the offsets are the first match, in code points. ok is false when there is nothing to point
// at: the text was not carried, the anchor_text is empty (a caret) or is nowhere in the body.
func reanchor(c document.Change, start, end int, anchorText string) (field string, newStart, newEnd int, ok bool) {
	if c.Conversion.MovedTo != "" {
		return c.Conversion.MovedTo, start, end, true
	}
	if anchorText == "" {
		return "", 0, 0, false
	}

	// The search is in the stored Markdown, which is what the offsets count and what
	// anchor_text was cut from; the plain text gave offsets into a different string (LBE-77).
	for _, id := range c.Conversion.Fields {
		if i := runeIndex(storedText(c.After[id]), anchorText); i >= 0 {
			return id, i, i + len([]rune(anchorText)), true
		}
	}

	return "", 0, 0, false
}

// backToContent says where a request anchored in field key points once the document is normal
// again: the same offsets when ContentKey holds the field's text unchanged, else the first
// place its anchor_text is found in ContentKey, else the same offsets, where the stale rule
// then compares whatever ContentKey holds there. Offsets count the stored Markdown.
func backToContent(c document.Change, key string, start, end int, anchorText string) (int, int) {
	content := storedText(c.After[document.ContentKey])
	if storedText(c.Before[key]) == content || anchorText == "" {
		return start, end
	}
	if i := runeIndex(content, anchorText); i >= 0 {
		return i, i + len([]rune(anchorText))
	}

	return start, end
}

// storedText is a field value as stored: the Markdown string the offsets of a request count
// (docs/review-requests.md), not the plain text search indexes. A value that is not a string
// has no offsets of its own; it is read as search reads it.
func storedText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	return search.FieldText(v)
}

// runeIndex is strings.Index in code points: the offset of the first needle in hay, or -1.
func runeIndex(hay, needle string) int {
	h, n := []rune(hay), []rune(needle)
	for i := 0; i+len(n) <= len(h); i++ {
		if string(h[i:i+len(n)]) == needle {
			return i
		}
	}

	return -1
}

// ReviewByID reads one review request as it is now, for announcing a change made elsewhere
// (the document write above). Not scoped by reach: the caller is server code that has just
// written it. ErrNotFound when it is gone or not a review request.
func (s *Service) ReviewByID(ctx context.Context, id string) (ReviewRequest, error) {
	return s.reviewByID(ctx, s.pool, id)
}

// ReviewsByID reads the review requests among ids in one query, keyed by id; an id that is
// gone or a plain comment is simply absent. For announcing what a document write moved or
// made stale (LFW-100 review), so a save that moves many costs one read, not one each.
func (s *Service) ReviewsByID(ctx context.Context, ids []string) (map[string]ReviewRequest, error) {
	out := map[string]ReviewRequest{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+reviewColumns+` FROM `+from+` WHERE c.id = ANY($1::uuid[]) AND c.review_status IS NOT NULL`, ids)
	if err != nil {
		return nil, fmt.Errorf("comment: read review requests: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r ReviewRequest
		if err := rows.Scan(r.dest()...); err != nil {
			return nil, fmt.Errorf("comment: read review requests scan: %w", err)
		}
		out[r.ID] = r
	}

	return out, rows.Err()
}
