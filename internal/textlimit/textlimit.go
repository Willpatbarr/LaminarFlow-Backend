/*
╔═ textlimit.go ════════════════════════════════════════════════════════════════════════
║  text limits · one counting rule for every user-written string
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      ErrBlank        error
║      ErrTooLong      error
║      ErrControl      error
║      FieldError      struct
║      Required        func
║      Optional        func
║      Line            func
║      OptionalLine    func
║      ChangedLine     func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      ticket · team · project  →  Create and Update, before any SQL
║      ChangedLine              →  Update only, once the stored value is read
║      internal/api             →  FieldError becomes a 422 at body.<field>
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

// Package textlimit is the one place that decides how long a string is.
//
// Characters, not bytes - the distinction internal/auth/password.go already makes for
// the password floor. A limit in bytes turns "200" into 66 Japanese characters, and a
// limit that is different for different alphabets is not a limit anyone can explain.
// A character here is a Unicode code point, which is what huma's minLength and
// maxLength count too (utf8.RuneCountInString, huma v2.39.1 validate.go), so the
// schema in the OpenAPI document and the check in the service agree on every input.
// It is not a grapheme cluster: a flag emoji is two code points and counts as two.
//
// The limits themselves live beside each resource (ticket.MaxTitleLength and so on);
// this package knows no resource, only how to count and what blank means.
package textlimit

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrBlank: nothing but whitespace, or nothing at all. In a Line, nothing visible.
	ErrBlank = errors.New("must not be blank")

	// ErrTooLong: more characters than the field allows.
	ErrTooLong = errors.New("is too long")

	// ErrControl: a line break or a control character in a Line.
	ErrControl = errors.New("must be one line, without line breaks or control characters")
)

/*
┏━ FieldError ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  a string the service refused, and which one
┣━ type ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      error
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Field     string     the JSON name: title, description, name
┃      Max       int        characters allowed
┃      Reason    error      ErrBlank · ErrTooLong · ErrControl
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      Required · Optional · Line · OptionalLine ·
┃      ChangedLine                    one per refused string
*/

// FieldError carries the field name so the API can place the failure at body.<field>
// without parsing a message. Field is the name on the wire, which is also the name in
// the service's params; they agree for every field that uses this.
type FieldError struct {
	Field  string
	Max    int
	Reason error
}

func (e *FieldError) Error() string {
	return fmt.Sprintf("%s %s", e.Field, e.Message())
}

func (e *FieldError) Unwrap() error { return e.Reason }

// Message is the part a person reads: what is wrong, without the field name.
func (e *FieldError) Message() string {
	if errors.Is(e.Reason, ErrTooLong) {
		return fmt.Sprintf("must be at most %d characters", e.Max)
	}

	return e.Reason.Error()
}

/*
┌─ textlimit ─────────────────────────────────────
│  checks a string that must say something
├─ in ────────────────────────────────────────────
│      field    string     the JSON name
│      s        string
│      limit    int        characters
├─ out ───────────────────────────────────────────
│      error               nil · *FieldError
├─ example ───────────────────────────────────────
│      "title", "   ", 200  →  ErrBlank
*/

func Required(field, s string, limit int) error {
	if strings.TrimSpace(s) == "" {
		return &FieldError{Field: field, Max: limit, Reason: ErrBlank}
	}

	return Optional(field, s, limit)
}

/*
┌─ textlimit ─────────────────────────────────────
│  checks a string that may be empty
├─ in ────────────────────────────────────────────
│      field    string     the JSON name
│      s        string
│      limit    int        characters
├─ out ───────────────────────────────────────────
│      error               nil · *FieldError
├─ example ───────────────────────────────────────
│      200 × "あ", 200  →  nil
*/

func Optional(field, s string, limit int) error {
	if utf8.RuneCountInString(s) > limit {
		return &FieldError{Field: field, Max: limit, Reason: ErrTooLong}
	}

	return nil
}

/*
┌─ textlimit ─────────────────────────────────────
│  checks a title or a name: one line that shows something
├─ in ────────────────────────────────────────────
│      field    string     the JSON name
│      s        string
│      limit    int        characters
├─ out ───────────────────────────────────────────
│      error               nil · *FieldError
├─ example ───────────────────────────────────────
│      "title", "\u200b", 200      →  ErrBlank
│      "title", "two\nlines", 200  →  ErrControl
*/

// Line is for what a list shows in one row (LBE-75). Required stays the rule for a body,
// which may have line breaks. The text is refused rather than cleaned, so what is stored
// is always what was sent.
func Line(field, s string, limit int) error {
	if strings.IndexFunc(s, visible) < 0 {
		return &FieldError{Field: field, Max: limit, Reason: ErrBlank}
	}
	if strings.IndexFunc(s, breaksLine) >= 0 {
		return &FieldError{Field: field, Max: limit, Reason: ErrControl}
	}

	return Optional(field, s, limit)
}

/*
┌─ textlimit ─────────────────────────────────────
│  checks a title that may be left out
├─ in ────────────────────────────────────────────
│      field    string     the JSON name
│      s        string
│      limit    int        characters
├─ out ───────────────────────────────────────────
│      error               nil · *FieldError
├─ example ───────────────────────────────────────
│      "title", "", 200  →  nil
*/

// OptionalLine is Line, except that the empty string is fine: an untitled document.
func OptionalLine(field, s string, limit int) error {
	if s == "" {
		return nil
	}

	return Line(field, s, limit)
}

/*
┌─ textlimit ─────────────────────────────────────
│  checks a title or a name an update sends
├─ in ────────────────────────────────────────────
│      field     string     the JSON name
│      s         string     as sent
│      stored    string     as it is in the row
│      limit     int        characters
├─ out ───────────────────────────────────────────
│      error               nil · *FieldError
├─ example ───────────────────────────────────────
│      "title", "a\tb", "a\tb", 200  →  nil
│      "title", "a\tb", "ab", 200    →  ErrControl
*/

// ChangedLine is OptionalLine for a value that differs from the stored one. Clients send the
// whole record on every update, so a title from before LBE-75 comes back with every edit of
// anything else and must not block it. It is the second of two checks: the caller has already
// applied Required or Optional, which hold for an unchanged value too.
func ChangedLine(field, s, stored string, limit int) error {
	if s == stored {
		return nil
	}

	return OptionalLine(field, s, limit)
}

// visible is false for a character that shows nothing by itself: whitespace, a control or
// format character (zero-width space, joiners, BOM), a Hangul filler, a variation selector,
// or the empty Braille cell. They stay allowed next to a visible one, because emoji and
// several scripts are written with them.
func visible(r rune) bool {
	return !unicode.IsSpace(r) && r != '\u2800' &&
		!unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// breaksLine is every control character, C1 included, and the two Unicode line breaks
// that are not control characters.
func breaksLine(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}
