// Package reachdb stores verified profile x model checks, one row per reach.Check.
package reachdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// schema keys a row by its cell; grp avoids the SQL keyword GROUP.
const schema = `
CREATE TABLE IF NOT EXISTS reach_checks (
	provider TEXT NOT NULL,
	profile TEXT NOT NULL,
	grp TEXT NOT NULL,
	model TEXT NOT NULL,
	schema_version INTEGER NOT NULL,
	host TEXT NOT NULL,
	auth TEXT NOT NULL,
	served TEXT NOT NULL,
	wire TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	status TEXT NOT NULL,
	http_status INTEGER NOT NULL,
	error_kind TEXT NOT NULL,
	checked_at TEXT NOT NULL,
	PRIMARY KEY (provider, profile, auth, grp, model)
);
CREATE INDEX IF NOT EXISTS idx_reach_checks_status ON reach_checks(status);
`

const columns = `provider, profile, grp, model, schema_version, host, auth, served, wire, endpoint, status,
	http_status, error_kind, checked_at`

const putSQL = `INSERT OR REPLACE INTO reach_checks (` + columns + `) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

// putArgs lists a check's values in the order of columns.
func putArgs(c reach.Check) []any {
	return []any{
		string(c.Cell.Provider), string(c.Cell.Profile), string(c.Cell.Group), string(c.Cell.Model), c.Schema,
		c.Cell.Host, string(c.Cell.Auth), string(c.Served), string(c.Wire), c.Endpoint, string(c.Status),
		c.HTTPStatus, c.ErrorKind, c.CheckedAt.UTC().Format(time.RFC3339Nano),
	}
}

// Store is the reach check database.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and migrates it to the current schema.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("reachdb: empty db path")
	}
	db, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlite.Reconcile(ctx, db, sqlite.Schema{Name: "reach", DDL: schema, DBPath: path}); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600) // reach.db stays owner-only like login-state.json and quota.json
	return &Store{db: db}, nil
}

// OpenReadOnly opens an existing database read-only without migrating it.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, err := sqlite.OpenReadOnlyContext(ctx, path)
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Put replaces the row with the same cell ID; an incomplete check is refused before any write.
func (s *Store) Put(ctx context.Context, c reach.Check) error {
	if err := c.Complete(); err != nil {
		return fmt.Errorf("reachdb: put: %w", err)
	}
	_, err := s.db.ExecContext(ctx, putSQL, putArgs(c)...)
	if err != nil {
		return fmt.Errorf("reachdb: put %s: %w", c.Cell.ID(), err)
	}
	return nil
}

// PutAll replaces the rows of one discovery run in a single transaction, so a reader sees the matrix before the run
// or after it, never part of it; one incomplete check refuses the whole run.
func (s *Store) PutAll(ctx context.Context, checks []reach.Check) error {
	for _, c := range checks {
		if err := c.Complete(); err != nil {
			return fmt.Errorf("reachdb: put: %w", err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reachdb: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	for _, c := range checks {
		if _, err := tx.ExecContext(ctx, putSQL, putArgs(c)...); err != nil {
			return fmt.Errorf("reachdb: put %s: %w", c.Cell.ID(), err)
		}
	}
	return tx.Commit()
}

// List returns every stored check ordered by cell.
func (s *Store) List(ctx context.Context) ([]reach.Check, error) {
	return s.query(ctx, "")
}

// Verified returns only the checks whose status is ok.
func (s *Store) Verified(ctx context.Context) ([]reach.Check, error) {
	return s.query(ctx, "WHERE status = '"+string(reach.CheckOK)+"'")
}

func (s *Store) query(ctx context.Context, where string) ([]reach.Check, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM reach_checks "+where+
		" ORDER BY provider, profile, auth, grp, model")
	if err != nil {
		return nil, fmt.Errorf("reachdb: query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []reach.Check
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reachdb: rows: %w", err)
	}
	return out, nil
}

// scan reads one row and refuses it when the stored check is no longer complete.
func scan(rows *sql.Rows) (reach.Check, error) {
	var (
		c                                   reach.Check
		provider, profile, grp, model, auth string
		served, wire, status, checkedAt     string
	)
	err := rows.Scan(&provider, &profile, &grp, &model, &c.Schema, &c.Cell.Host, &auth, &served, &wire,
		&c.Endpoint, &status, &c.HTTPStatus, &c.ErrorKind, &checkedAt)
	if err != nil {
		return c, fmt.Errorf("reachdb: scan: %w", err)
	}
	t, err := time.Parse(time.RFC3339Nano, checkedAt)
	if err != nil {
		return c, fmt.Errorf("reachdb: checked_at %q: %w", checkedAt, err)
	}
	c.Cell.Provider, c.Cell.Profile = route.ProviderID(provider), route.ProfileID(profile)
	c.Cell.Group, c.Cell.Model, c.Cell.Auth = reach.Group(grp), route.ModelID(model), reach.AuthKind(auth)
	c.Served, c.Wire, c.Status, c.CheckedAt = route.ModelID(served), route.Wire(wire), reach.CheckStatus(status), t.UTC()
	if err := c.Complete(); err != nil {
		return c, fmt.Errorf("reachdb: stored row: %w", err)
	}
	return c, nil
}
