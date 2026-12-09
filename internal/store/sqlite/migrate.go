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

// Snapshot writes a transactionally consistent copy of the database at src to dst, WAL content included.
func Snapshot(ctx context.Context, src, dst string) error {
	// VACUUM INTO is refused under query_only, so this handle is read-only by mode alone; dst must not exist.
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
