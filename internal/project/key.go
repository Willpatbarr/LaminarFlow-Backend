/*
╔═ key.go ══════════════════════════════════════════════════════════════════════════════
║  project · the letters of a ticket id
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      ErrKeyInvalid       error
║      ErrKeyTaken         error
║      ValidKey            func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      Create · Update   →  choosing or checking a project's key
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A ticket is MMA-1234: the project's key, a hyphen, the ticket's number (0054). The key
// is three to five capital letters, and unique within the workspace so the id names one
// ticket for everyone who can see it.
const (
	MinKeyLength = 3
	MaxKeyLength = 5
)

// ErrKeyInvalid is a key that is not three to five capital letters.
var ErrKeyInvalid = errors.New("project: a key is 3 to 5 capital letters")

// ErrKeyTaken is a key another project of the workspace already has.
var ErrKeyTaken = errors.New("project: another project of this workspace has that key")

// fallbackKey is the key of a project whose name has no letter in it at all.
const fallbackKey = "PRJ"

const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// ValidKey reports whether key is three to five capital letters, the shape 0054's
// project_key_shape holds the column to.
func ValidKey(key string) bool {
	if len(key) < MinKeyLength || len(key) > MaxKeyLength {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 'A' || key[i] > 'Z' {
			return false
		}
	}

	return true
}

// baseKey is the key a name suggests, before anyone asks whether it is free. Three words
// or more give their initials, up to five; anything shorter gives its first three
// letters, padded with X. 0054's backfill makes the same choice in SQL, so a project made
// before the column existed and one made after it are keyed alike.
//
//	"Member Mobile App"  →  MMA
//	"Core"               →  COR
//	"QA"                 →  QAX
//	"2026"               →  PRJ
func baseKey(name string) string {
	words := strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool {
		return r < 'A' || r > 'Z'
	})

	var base string
	if len(words) >= 3 {
		for _, w := range words[:min(len(words), MaxKeyLength)] {
			base += w[:1]
		}
	} else {
		base = strings.Join(words, "")
		base = base[:min(len(base), MinKeyLength)]
	}

	if base == "" {
		return fallbackKey
	}
	for len(base) < MinKeyLength {
		base += "X"
	}

	return base
}

// freeKey is base when nobody has it, and otherwise its first three letters with a
// fourth, A to Z, and then a fifth. Seven hundred and three candidates; a workspace that
// has used every one of them for one stem is told so rather than given a sixth letter.
func freeKey(base string, taken map[string]bool) (string, error) {
	if !taken[base] {
		return base, nil
	}

	stem := base[:MinKeyLength]
	for i := 0; i < len(alphabet); i++ {
		if c := stem + alphabet[i:i+1]; !taken[c] {
			return c, nil
		}
	}
	for i := 0; i < len(alphabet); i++ {
		for j := 0; j < len(alphabet); j++ {
			if c := stem + alphabet[i:i+1] + alphabet[j:j+1]; !taken[c] {
				return c, nil
			}
		}
	}

	return "", ErrKeyTaken
}

// chooseKey returns the key a project is about to be written with: wanted if it is valid
// and free, and otherwise one derived from name.
//
// It takes a lock first, and that lock is the whole of the workspace-wide uniqueness.
// project has no workspace column, so the constraint 0054 could write is UNIQUE
// (team_id, key); two teams of one workspace are kept apart here instead. Every write of
// a key goes through this function, in this package, which sqlguard holds to being the
// table's only writer - so two writers choosing at once queue on the lock and the second
// sees the first's key. The lock is the transaction's, and goes when it ends.
//
// except is the project being re-keyed, which does not collide with itself; "" on create.
func chooseKey(ctx context.Context, tx pgx.Tx, workspaceID, except, wanted, name string) (string, error) {
	if wanted != "" && !ValidKey(wanted) {
		return "", ErrKeyInvalid
	}

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('project_key:' || $1::text, 0))`, workspaceID); err != nil {
		return "", fmt.Errorf("project: lock keys: %w", err)
	}

	rows, err := tx.Query(ctx,
		`SELECT p.key
		   FROM project p
		   JOIN team tm ON tm.id = p.team_id
		  WHERE tm.workspace_id = $1::uuid AND p.key IS NOT NULL
		    AND ($2 = '' OR p.id <> $2::uuid)`, workspaceID, except)
	if err != nil {
		return "", fmt.Errorf("project: read keys: %w", err)
	}
	defer rows.Close()

	taken := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return "", fmt.Errorf("project: scan key: %w", err)
		}
		taken[k] = true
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("project: read keys: %w", err)
	}

	if wanted != "" {
		if taken[wanted] {
			return "", ErrKeyTaken
		}

		return wanted, nil
	}

	return freeKey(baseKey(name), taken)
}
