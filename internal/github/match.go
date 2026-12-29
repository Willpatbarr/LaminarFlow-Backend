/*
╔═ match.go ════════════════════════════════════════════════════════════════════════════
║  github · ticket ids in text people wrote
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      mentions    func
║      closes      func
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package github

import (
	"regexp"
	"strings"
)

// id is the shape of a ticket id: a project key (internal/project: ValidKey), a hyphen, a
// number. Plenty of other things have it - SHA-256, UTF-8 - and find no ticket.
const id = `[A-Za-z]{3,5}-[0-9]{1,9}`

var (
	idPattern = regexp.MustCompile(`\b` + id + `\b`)

	// "Fixes LBE-84", "closes: LBE-84, LBE-85 and LBE-86". The word and the id need a
	// space or a colon between them, so the branch name fix/LBE-84 is not a promise.
	closePattern = regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|close[sd]?|resolve[sd]?)(?:\s*:\s*|\s+)(` +
		id + `(?:(?:\s*,\s*(?:and\s+)?|\s+and\s+|\s*&\s*)` + id + `)*)\b`)
)

// mentions is every ticket id in the texts, in capitals, each once, in order.
func mentions(texts ...string) []string {
	var out []string
	had := map[string]bool{}
	for _, text := range texts {
		for _, m := range idPattern.FindAllString(text, -1) {
			if m = strings.ToUpper(m); !had[m] {
				had[m] = true
				out = append(out, m)
			}
		}
	}

	return out
}

// closes is the ids the text says it finishes.
func closes(text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range closePattern.FindAllStringSubmatch(text, -1) {
		for _, one := range mentions(m[1]) {
			out[one] = true
		}
	}

	return out
}

// firstLine is a commit's subject. Ids further down are usually about other work ("as
// LBE-75 did"), so only a closing word counts there.
func firstLine(message string) string {
	line, _, _ := strings.Cut(message, "\n")

	return strings.TrimSpace(line)
}

// named is every ticket a piece of work is about, and whether it says it finishes it:
// the ids in the headline, plus any the body closes.
func named(body string, headline ...string) map[string]bool {
	closing := closes(strings.Join(append(headline, body), "\n"))
	for _, one := range mentions(headline...) {
		if !closing[one] {
			closing[one] = false
		}
	}

	return closing
}
