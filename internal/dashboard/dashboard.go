/*
╔═ dashboard.go ════════════════════════════════════════════════════════════════════════
║  dashboard · reading, changing and undoing an account's dashboard
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      Dashboard           struct
║      Service             struct
║      ErrVersionNotFound  error
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api  →  /api/v1/dashboard · the MCP dashboard tools · DELETE /api/v1/projects/{id}
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrVersionNotFound: there is nothing to undo, or the version asked for is no longer kept.
var ErrVersionNotFound = errors.New("dashboard: no such version")

// History is how many versions are kept for undo, the current one included.
const History = 50

// Dashboard is one account's dashboard. Version 0 is one nobody has changed yet: empty, and
// with a zero UpdatedAt.
type Dashboard struct {
	Version   int
	Boxes     []Box
	UpdatedAt time.Time
}

// Service is the only thing that reads or writes the dashboard table. The account is the
// whole of its scoping: a dashboard is its owner's alone, so there is no reach to check.
type Service struct {
	pool *pgxpool.Pool
}

// NewService returns a Service over pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// read is the newest version no later than atMost (0: the newest there is), without the boxes
// of projects that no longer exist. DropProject takes those off as a project is deleted, but
// not off the versions kept for undo, nor off a dashboard being given the box just then.
func read(ctx context.Context, q querier, accountID string, atMost int) (Dashboard, error) {
	var (
		d   Dashboard
		raw []byte
	)

	err := q.QueryRow(ctx,
		`SELECT version,
		        (SELECT coalesce(jsonb_agg(b.box ORDER BY b.n), '[]')
		           FROM jsonb_array_elements(layout) WITH ORDINALITY AS b(box, n)
		          WHERE EXISTS (SELECT 1 FROM project p WHERE p.id = (b.box->>'project_id')::uuid)),
		        created_at
		   FROM dashboard
		  WHERE account_id = $1::uuid AND ($2 = 0 OR version <= $2)
		  ORDER BY version DESC LIMIT 1`, accountID, atMost).Scan(&d.Version, &raw, &d.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Dashboard{Boxes: []Box{}}, nil
	}
	if err != nil {
		return Dashboard{}, fmt.Errorf("dashboard: read: %w", err)
	}
	if err := json.Unmarshal(raw, &d.Boxes); err != nil {
		return Dashboard{}, fmt.Errorf("dashboard: layout of version %d: %w", d.Version, err)
	}

	return d, nil
}

// Get is the account's dashboard; an empty one when it has none.
func (s *Service) Get(ctx context.Context, accountID string) (Dashboard, error) {
	return read(ctx, s.pool, accountID, 0)
}

// Result is what Apply made.
type Result struct {
	Dashboard Dashboard

	// Skipped holds the index of every change that no longer applied, in order.
	Skipped []int

	// Changed is false when nothing was written: every change was skipped, or the layout
	// came out the same. There is then nothing to announce.
	Changed bool
}

/*
┌─ Service ───────────────────────────────────────
│  applies changes in order, in one transaction
├─ in ────────────────────────────────────────────
│      accountID    string
│      changes      []Change
│      strict       bool       true: the first change that does not apply fails them all
├─ out ───────────────────────────────────────────
│      Result
│      error        *Invalid · Err…, only when strict
├─ example ───────────────────────────────────────
│      remove_piece twice, not strict  →  Skipped [1]
*/

// Not strict is for the app, which queues changes while it is offline and sends them again
// when it did not hear the answer. A piece that is already there, or already gone, is then
// the change having worked, and a box someone else removed takes its later changes with it.
// One bad change must not hold up the ones queued behind it either, so every failure skips.
// Strict is for an agent, which needs to be told.
//
// Whether the account can read what a change names is not looked up here: the caller has
// done that (internal/api: readableChanges, and the MCP tools).
func (s *Service) Apply(ctx context.Context, accountID string, changes []Change, strict bool) (Result, error) {
	var res Result

	err := write(ctx, s.pool, accountID, func(tx pgx.Tx, cur Dashboard) ([]Box, error) {
		boxes := clone(cur.Boxes)

		for i, c := range changes {
			next, err := apply(boxes, c)
			if err != nil {
				if strict {
					return nil, err
				}
				res.Skipped = append(res.Skipped, i)

				continue
			}
			boxes = next
		}

		return boxes, nil
	}, &res)

	return res, err
}

// Undo puts back an earlier version, as a new version: the one before the current when to
// is nil. Version 0 is the empty dashboard everything starts from.
func (s *Service) Undo(ctx context.Context, accountID string, to *int) (Result, error) {
	var res Result

	err := write(ctx, s.pool, accountID, func(tx pgx.Tx, cur Dashboard) ([]Box, error) {
		want := cur.Version - 1
		if to != nil {
			want = *to
		}
		if want < 0 || want > cur.Version {
			return nil, ErrVersionNotFound
		}
		if want == 0 {
			return []Box{}, nil
		}

		old, err := read(ctx, tx, accountID, want)
		if err != nil {
			return nil, err
		}
		if old.Version != want {
			return nil, ErrVersionNotFound
		}

		return old.Boxes, nil
	}, &res)

	return res, err
}

// DropProject takes a project's box off every dashboard that has one, in tx, which is about to
// delete the project. It returns the changed dashboards by account, for the caller to announce
// once tx is committed.
func (s *Service) DropProject(ctx context.Context, tx pgx.Tx, projectID string) (map[string]Dashboard, error) {
	// In one order, so that two projects deleted at once do not wait for each other's locks.
	rows, err := tx.Query(ctx,
		`SELECT account_id::text
		   FROM (SELECT DISTINCT ON (account_id) account_id, layout
		           FROM dashboard ORDER BY account_id, version DESC) newest
		  WHERE layout @> jsonb_build_array(jsonb_build_object('project_id', $1::uuid::text))
		  ORDER BY account_id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("dashboard: find project: %w", err)
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("dashboard: find project: %w", err)
	}

	changed := map[string]Dashboard{}
	for _, accountID := range accounts {
		var res Result
		if err := write(ctx, tx, accountID, func(_ pgx.Tx, cur Dashboard) ([]Box, error) {
			return After(cur.Boxes, Change{Do: RemoveProject, ProjectID: projectID}), nil
		}, &res); err != nil {
			return nil, err
		}
		if res.Changed {
			changed[accountID] = res.Dashboard
		}
	}

	return changed, nil
}

// write runs one change to the current dashboard under a lock on the account, and stores
// what comes out as the next version. The lock is advisory because an account with no
// dashboard yet has no row to lock. db is the pool, or a transaction to do it in.
func write(ctx context.Context, db beginner, accountID string, change func(tx pgx.Tx, cur Dashboard) ([]Box, error), res *Result) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dashboard:' || lower($1), 0))`, accountID); err != nil {
			return fmt.Errorf("dashboard: lock: %w", err)
		}

		cur, err := read(ctx, tx, accountID, 0)
		if err != nil {
			return err
		}

		boxes, err := change(tx, cur)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(boxes, cur.Boxes) {
			res.Dashboard = cur

			return nil
		}

		raw, err := json.Marshal(boxes)
		if err != nil {
			return fmt.Errorf("dashboard: marshal: %w", err)
		}

		next := Dashboard{Version: cur.Version + 1, Boxes: boxes}
		if err := tx.QueryRow(ctx,
			`INSERT INTO dashboard (account_id, version, layout) VALUES ($1::uuid, $2, $3::jsonb) RETURNING created_at`,
			accountID, next.Version, raw).Scan(&next.UpdatedAt); err != nil {
			return fmt.Errorf("dashboard: insert: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM dashboard WHERE account_id = $1::uuid AND version <= $2`,
			accountID, next.Version-History); err != nil {
			return fmt.Errorf("dashboard: prune: %w", err)
		}

		res.Dashboard, res.Changed = next, true

		return nil
	})
}
