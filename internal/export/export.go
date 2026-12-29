// Package export writes the caller's workspace as a zip of plain files: one JSON file per
// table and one Markdown file per document. It is the "take your data and leave" format
// (Master Spec §10, §14), for people and scripts; it is not a backup. A backup is
// scripts/backup.sh, which captures the database and the attachment bytes exactly.
//
// Everything is read in one REPEATABLE READ, read-only transaction, so the files agree
// with each other even while the app is being written to.
package export

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/aspect"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// skipTables are never exported. Credentials and live sessions are not data a person
// takes with them (exporting them would turn the zip into something to guard like the
// database), and search_index is derived: `reindex` rebuilds it from the documents.
// schema_migrations is carried in the manifest as a single version instead.
var skipTables = map[string]bool{
	"schema_migrations": true,
	"search_index":      true,
	"session":           true,
	"api_token":         true,
	// An invite code grants a team to whoever holds it, so it is a credential too (ADR 0009):
	// never in any export, the operator's included.
	"team_invite_code": true,
	// What the GitHub poller read last (0059). It is about repositories rather than anyone's
	// teams, so it has no scope to export by, and polling reads it again.
	"github_feed": true,
	"github_run":  true,
}

// dropColumns are removed from a table that is exported. A password hash is a credential
// in the same way a token is.
var dropColumns = map[string][]string{
	"account":  {"password_hash"},
	"document": {"body"}, // written to documents/<id>.md instead
}

// Scoping (LMRBE-57, ADR 0009). The endpoint's export holds only what its caller can read
// over the API: the rows of the teams the caller is a member of, the documents the
// document rule lets them see, the people who share a team with them, private saved views
// only if they are the caller's own, and the caller's own dashboard. Each table has a rule
// below, a WHERE clause over the row `t` with $2 as the caller's account id. A table with
// no rule is refused rather than copied whole, so a new table cannot leak by default: give
// it a rule here when it is added. The operator's cmd/export (WriteAll) takes no caller
// and copies every row of every workspace, as before - except skipTables.
var (
	inWorkspaces = `(SELECT wm.workspace_id FROM workspace_member wm WHERE wm.account_id = $2::uuid)`
	inTeams      = `(SELECT tm.id FROM team tm WHERE ` + account.InTeam("tm.id", "$2") + `)`
	inProjects   = `(SELECT p.id FROM project p WHERE p.team_id IN ` + inTeams + `)`
	inTickets    = `(SELECT tk.id FROM ticket tk WHERE tk.project_id IN ` + inProjects + `)`
	inDocuments  = `(SELECT d.id FROM document d WHERE ` + account.CanSeeDocument("d", "$2") + `)`
	inComments   = `(SELECT c.id FROM comment c WHERE c.ticket_id IN ` + inTickets + ` OR c.document_id IN ` + inDocuments + `)`
	// The people the members list shows: the caller, and whoever shares a team with them.
	inPeople = `(SELECT m.account_id FROM workspace_member m
	              WHERE m.workspace_id IN ` + inWorkspaces + `
	                AND (m.account_id = $2::uuid OR ` + account.SharesTeam("m.account_id", "$2", "m.workspace_id") + `))`

	byTeam          = `t.team_id IN ` + inTeams
	byProject       = `t.project_id IN ` + inProjects
	byTicket        = `t.ticket_id IN ` + inTickets
	byTicketOrDoc   = `(t.ticket_id IN ` + inTickets + ` OR t.document_id IN ` + inDocuments + `)`
	byCallerAccount = `t.account_id = $2::uuid`
)

var scopeRules = map[string]string{
	"account":              `t.id IN ` + inPeople,
	"activity":             byTicketOrDoc,
	"aspect_type":          byTeam,
	"aspect_type_field":    `t.aspect_type_id IN (SELECT a.id FROM aspect_type a WHERE a.team_id IN ` + inTeams + `)`,
	"attachment":           byTicketOrDoc,
	"board":                byTeam,
	"board_column":         byTeam,
	"board_column_status":  byTeam,
	"comment":              byTicketOrDoc,
	"comment_reviewer":     `t.comment_id IN ` + inComments,
	"dashboard":            byCallerAccount,
	"document":             `t.id IN ` + inDocuments,
	"document_folder":      byProject,
	"epic":                 byProject,
	"github_automation":    byTeam,
	"github_event":         byTicket,
	"github_link":          byTicket,
	"github_rule":          byTeam,
	"github_rule_from":     `t.status_id IN (SELECT st.id FROM status st WHERE st.team_id IN ` + inTeams + `)`,
	"idempotency_key":      byCallerAccount,
	"label":                byTeam,
	"milestone":            byProject,
	"project":              byTeam,
	"saved_view":           byTeam + ` AND (t.is_shared OR t.owner_account_id = $2::uuid)`,
	"search_index_version": `$2::uuid IS NOT NULL`, // one number, no workspace data; every rule names $2
	"setting":              `(t.workspace_id IN ` + inWorkspaces + ` OR t.team_id IN ` + inTeams + `)`,
	"sprint":               byProject,
	"status":               byTeam,
	"team":                 `t.id IN ` + inTeams,
	"team_board":           byTeam,
	"team_column":          byTeam,
	"team_column_status":   byTeam,
	"team_member":          byTeam,
	"ticket":               byProject,
	"ticket_counter":       byProject,
	"ticket_document":      `t.ticket_id IN ` + inTickets + ` AND t.document_id IN ` + inDocuments,
	"ticket_label":         byTicket,
	"ticket_sprint":        byTicket,
	"workspace":            `t.id IN ` + inWorkspaces,
	"workspace_member":     `t.workspace_id IN ` + inWorkspaces + ` AND t.account_id IN ` + inPeople,
}

// Manifest describes one export. It is the first thing to read and is written last, so
// its counts are of what the zip actually holds.
type Manifest struct {
	ExportedAt    time.Time      `json:"exported_at"`
	SchemaVersion int            `json:"schema_version"`
	Files         map[string]int `json:"files" doc:"rows per JSON file"`
	Documents     int            `json:"documents" doc:"Markdown files under documents/"`
	Notes         []string       `json:"notes"`
}

// Service reads the export.
type Service struct {
	pool    *pgxpool.Pool
	docs    *document.Service
	aspects *aspect.Service
}

func NewService(pool *pgxpool.Pool, docs *document.Service, aspects *aspect.Service) *Service {
	return &Service{pool: pool, docs: docs, aspects: aspects}
}

// Write streams the zip of what accountID can read to w. A failure part-way leaves a
// truncated zip, so a caller that can still report an error (the HTTP handler) writes to
// a buffer first.
func (s *Service) Write(ctx context.Context, w io.Writer, accountID string) (Manifest, error) {
	if accountID == "" {
		return Manifest{}, fmt.Errorf("export: no caller")
	}

	return s.write(ctx, w, accountID)
}

// WriteAll streams every row of every workspace to w. It is for the operator's
// cmd/export, which already holds the database; never for a request.
func (s *Service) WriteAll(ctx context.Context, w io.Writer) (Manifest, error) {
	return s.write(ctx, w, "")
}

func (s *Service) write(ctx context.Context, w io.Writer, accountID string) (Manifest, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Manifest{}, fmt.Errorf("export: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only; nothing to lose

	now := time.Now().UTC().Truncate(time.Second)
	m := Manifest{ExportedAt: now, Files: map[string]int{}, Notes: []string{
		"Attachment file contents are not in this export, only their records (attachments.json). Use scripts/backup.sh to capture the files.",
		"Document bodies are Markdown under documents/<id>.md. Aspect documents have one section per field, headed by the field's label.",
		"Passwords, API tokens and sessions are never exported. search_index is derived and rebuilt by `reindex`.",
	}}

	if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&m.SchemaVersion); err != nil {
		return Manifest{}, fmt.Errorf("export: schema version: %w", err)
	}

	zw := zip.NewWriter(w)
	add := func(name string, data []byte) error {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	}

	tables, err := tableNames(ctx, tx)
	if err != nil {
		return Manifest{}, err
	}

	for _, t := range tables {
		where := "true"
		if accountID != "" {
			rule, ok := scopeRules[t]
			if !ok {
				return Manifest{}, fmt.Errorf("export: table %s has no scope rule", t)
			}
			where = rule
		}

		raw, n, err := dumpTable(ctx, tx, t, where, accountID)
		if err != nil {
			return Manifest{}, err
		}

		name := plural(t) + ".json"
		pretty, err := indent(raw)
		if err != nil {
			return Manifest{}, fmt.Errorf("export: %s: %w", name, err)
		}
		if err := add(name, pretty); err != nil {
			return Manifest{}, fmt.Errorf("export: write %s: %w", name, err)
		}
		m.Files[name] = n
	}

	docs, err := s.docs.Export(ctx, tx, accountID)
	if err != nil {
		return Manifest{}, err
	}
	labels, err := s.aspects.AllFields(ctx, tx)
	if err != nil {
		return Manifest{}, err
	}
	for _, d := range docs {
		if err := add("documents/"+d.ID+".md", []byte(Markdown(d, labels))); err != nil {
			return Manifest{}, fmt.Errorf("export: write document %s: %w", d.ID, err)
		}
	}
	m.Documents = len(docs)

	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := add("manifest.json", append(body, '\n')); err != nil {
		return Manifest{}, err
	}
	if err := zw.Close(); err != nil {
		return Manifest{}, fmt.Errorf("export: close zip: %w", err)
	}

	return m, nil
}

func tableNames(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return nil, fmt.Errorf("export: list tables: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if !skipTables[n] {
			out = append(out, n)
		}
	}

	return out, rows.Err()
}

// dumpTable returns the table's rows that match where as a JSON array, ordered by each
// row's own text so the output is the same twice, and the row count. The table name comes
// from the catalogue and is quoted as an identifier regardless; where is one of the
// constant rules above, never request text, and its $2 is accountID.
func dumpTable(ctx context.Context, tx pgx.Tx, table, where, accountID string) ([]byte, int, error) {
	drop := dropColumns[table]
	if drop == nil {
		drop = []string{}
	}

	args := []any{drop}
	if accountID != "" {
		args = append(args, accountID)
	}

	var (
		raw string
		n   int
	)
	err := tx.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) - $1::text[] ORDER BY t::text), '[]'::jsonb)::text, count(*)
		FROM `+pgx.Identifier{table}.Sanitize()+` t WHERE `+where, args...).Scan(&raw, &n)
	if err != nil {
		return nil, 0, fmt.Errorf("export: read %s: %w", table, err)
	}

	return []byte(raw), n, nil
}

func indent(raw []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}

	return append(out, '\n'), nil
}

// plural names a table's file. A "y" after a vowel takes a plain "s": key, keys.
func plural(t string) string {
	switch {
	case strings.HasSuffix(t, "s"):
		return t + "es"
	case strings.HasSuffix(t, "y") && !strings.ContainsAny(t[max(0, len(t)-2):len(t)-1], "aeiou"):
		return strings.TrimSuffix(t, "y") + "ies"
	}

	return t + "s"
}

// Labels maps an aspect type id to its fields in display order.
type Labels map[string][]aspect.Field

// Markdown renders a document as one file. A normal document is its title and its
// content. An aspect document is its title and one "## label" section per field, in the
// type's field order. A body key that is no longer a field of the type (a field removed
// after values were written) is kept under its raw id rather than dropped: an export
// that silently loses text is worse than an untidy heading.
func Markdown(d document.Document, labels Labels) string {
	var b strings.Builder

	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = "Untitled"
	}
	b.WriteString("# " + oneLine(title) + "\n")

	text := func(key string) string {
		s, _ := d.Body[key].(string)
		return strings.TrimSpace(s)
	}

	if d.AspectTypeID == nil {
		if s := text(document.ContentKey); s != "" {
			b.WriteString("\n" + s + "\n")
		}
		return b.String()
	}

	seen := map[string]bool{}
	section := func(heading, key string) {
		seen[key] = true
		b.WriteString("\n## " + oneLine(heading) + "\n")
		if s := text(key); s != "" {
			b.WriteString("\n" + s + "\n")
		}
	}

	for _, f := range labels[*d.AspectTypeID] {
		section(f.Label, f.ID)
	}

	var rest []string
	for k := range d.Body {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		if _, ok := d.Body[k].(string); ok {
			section(k, k)
		}
	}

	return b.String()
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
