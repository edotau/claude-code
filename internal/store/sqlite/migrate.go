package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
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
		if err := backup(ctx, db, dbPath, current); err != nil {
			return err
		}
	}
	for _, s := range steps {
		if s.Version <= current {
			continue
		}
		if err := WithTx(ctx, db, func(tx *sql.Tx) error { return applyStep(ctx, tx, s) }); err != nil {
			return fmt.Errorf("sqlite: migration %d %q: %w", s.Version, s.Name, err)
		}
	}
	return nil
}

func applyStep(ctx context.Context, tx *sql.Tx, s Step) error {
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

func backup(ctx context.Context, db *sql.DB, dbPath string, version int) error {
	// Fold the WAL into the main file so a plain copy is complete.
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("sqlite: checkpoint before backup: %w", err)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		return fmt.Errorf("sqlite: read for backup: %w", err)
	}
	if err := os.WriteFile(fmt.Sprintf("%s.bak-v%d", dbPath, version), data, 0o600); err != nil {
		return fmt.Errorf("sqlite: write backup: %w", err)
	}
	return nil
}
