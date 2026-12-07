package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
)

// Step is one schema migration; SQL runs before Fn, then user_version is set to Version.
type Step struct {
	Version int
	Name    string
	SQL     string
	Fn      func(context.Context, *sql.Tx) error
}

// UserVersion returns PRAGMA user_version.
func UserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("sqlite: read user_version: %w", err)
	}
	return v, nil
}

func validateSteps(steps []Step) (int, error) {
	prev := 0
	for _, s := range steps {
		if s.Version <= prev {
			return 0, fmt.Errorf("sqlite: migration %q version %d not strictly ascending after %d", s.Name, s.Version, prev)
		}
		prev = s.Version
	}
	return prev, nil
}

// Migrate applies steps newer than the current user_version, backing up a versioned file DB first.
func Migrate(ctx context.Context, db *sql.DB, dbPath string, steps []Step) error {
	latest, err := validateSteps(steps)
	if err != nil {
		return err
	}
	current, err := UserVersion(ctx, db)
	if err != nil {
		return err
	}
	if current > latest {
		return fmt.Errorf("sqlite: database schema v%d is newer than supported v%d", current, latest)
	}
	if current == latest {
		return nil
	}
	if dbPath != "" && current > 0 {
		if err := backup(ctx, dbPath, latest); err != nil {
			return err
		}
	}
	for _, s := range steps {
		if err := WithTx(ctx, db, func(tx *sql.Tx) error { return applyStep(ctx, tx, s) }); err != nil {
			return fmt.Errorf("sqlite: migration %d %q: %w", s.Version, s.Name, err)
		}
	}
	return nil
}

// applyStep re-reads user_version under the write lock, so a step another process already applied is skipped.
func applyStep(ctx context.Context, tx *sql.Tx, s Step) error {
	var current int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if s.Version <= current {
		return nil
	}
	if s.SQL != "" {
		if _, err := tx.ExecContext(ctx, s.SQL); err != nil {
			return err
		}
	}
	if s.Fn != nil {
		if err := s.Fn(ctx, tx); err != nil {
			return err
		}
	}
	// PRAGMA does not accept bound parameters; Version is an int.
	_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", s.Version))
	return err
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

// backup names the copy after the version the snapshot itself holds; one already at latest needs no backup.
func backup(ctx context.Context, dbPath string, latest int) error {
	dir, err := os.MkdirTemp(filepath.Dir(dbPath), ".backup-*")
	if err != nil {
		return fmt.Errorf("sqlite: backup dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	temp := filepath.Join(dir, "snapshot.db")
	if err := Snapshot(ctx, dbPath, temp); err != nil {
		return err
	}
	version, err := snapshotVersion(ctx, temp)
	if err != nil {
		return err
	}
	if version == 0 || version >= latest {
		return nil
	}
	if err := os.Rename(temp, fmt.Sprintf("%s.bak-v%d", dbPath, version)); err != nil {
		return fmt.Errorf("sqlite: write backup: %w", err)
	}
	return nil
}

func snapshotVersion(ctx context.Context, path string) (int, error) {
	copied, err := OpenReadOnly(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = copied.Close() }()
	return UserVersion(ctx, copied)
}
