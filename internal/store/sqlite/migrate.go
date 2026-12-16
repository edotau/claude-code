package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

// UserVersion returns PRAGMA user_version.
func UserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("sqlite: read user_version: %w", err)
	}
	return v, nil
}

// Snapshot copies src to a new dst via VACUUM INTO on a mode=ro handle (query_only refuses it); dst must not exist.
func Snapshot(ctx context.Context, src, dst string) error {
	db, err := sql.Open(driverName, fileDSN(src, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return fmt.Errorf("sqlite: open %s: %w", src, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return fmt.Errorf("sqlite: snapshot %s into %s: %w", src, dst, err)
	}
	return nil
}
