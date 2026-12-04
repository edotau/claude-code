// Package sqlite opens SQLite databases with consistent pragmas and runs migrations.
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const driverName = "sqlite"

func fileDSN(path, query string) string {
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath()}
	return u.String() + "?" + query
}

// Open opens (creating if needed) a WAL-mode database; BeginTx issues BEGIN IMMEDIATE via _txlock.
func Open(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("sqlite: create dir: %w", err)
	}
	dsn := fileDSN(path, "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"+
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}
	// One connection keeps PRAGMA state uniform and serializes in-process writes.
	db.SetMaxOpenConns(1)
	pragmas := []string{
		"PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000",
	}
	if err := execAll(db, pragmas); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// OpenMemory opens a private in-memory database; one connection is required or each conn gets its own DB.
func OpenMemory() (*sql.DB, error) {
	db, err := sql.Open(driverName, ":memory:")
	if err != nil {
		return nil, fmt.Errorf("sqlite: open memory: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := execAll(db, []string{"PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000"}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// OpenReadOnly opens an existing database read-only; it never creates a file.
func OpenReadOnly(path string) (*sql.DB, error) {
	return OpenReadOnlyContext(context.Background(), path)
}

// OpenReadOnlyContext is OpenReadOnly with ping and busy waits bounded by ctx's deadline, for latency-capped readers.
func OpenReadOnlyContext(ctx context.Context, path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("sqlite: stat %s: %w", path, err)
	}
	dsn := fileDSN(path, fmt.Sprintf("mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(%d)&_pragma=foreign_keys(1)",
		busyTimeoutMS(ctx)))
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping %s: %w", path, err)
	}
	return db, nil
}

// busyTimeoutMS caps the 5s lock wait at ctx's remaining time so a contended database cannot outlast the caller.
func busyTimeoutMS(ctx context.Context) int64 {
	const defaultMS = 5000
	deadline, ok := ctx.Deadline()
	if !ok {
		return defaultMS
	}
	return max(1, min(defaultMS, time.Until(deadline).Milliseconds()))
}

func execAll(db *sql.DB, stmts []string) error {
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("sqlite: %s: %w", s, err)
		}
	}
	return nil
}
