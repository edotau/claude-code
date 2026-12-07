package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

var notesV1 = sqlite.Step{Version: 1, Name: "notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);"}

// notesV2 seeds through Fn, so a re-run would surface as a duplicate row.
var notesV2 = sqlite.Step{Version: 2, Name: "seed", Fn: func(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO notes (body) VALUES ('seeded')")
	return err
}}

func openMigrated(t *testing.T, path string, steps ...sqlite.Step) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db, path, steps); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func countNotes(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM notes").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOpenCreatesParentDirInWALMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "app.db")
	db := openMigrated(t, path, notesV1)

	var mode string
	if err := db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q; want wal", mode)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created: %v", err)
	}
}

func TestMigrateIsIdempotentAndBacksUpBeforeUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	db := openMigrated(t, path, notesV1)
	if _, err := db.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES ('user data')"); err != nil {
		t.Fatal(err)
	}

	// Upgrading a populated v1 file snapshots it first, then applies only the new step.
	steps := []sqlite.Step{notesV1, notesV2}
	if err := sqlite.Migrate(t.Context(), db, path, steps); err != nil {
		t.Fatalf("Migrate to v2: %v", err)
	}
	if _, err := os.Stat(path + ".bak-v1"); err != nil {
		t.Fatalf("no pre-upgrade backup: %v", err)
	}
	// Re-running, also through a fresh handle, changes nothing.
	if err := sqlite.Migrate(t.Context(), db, path, steps); err != nil {
		t.Fatalf("Migrate again: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrated(t, path, steps...)

	if v, err := sqlite.UserVersion(t.Context(), db); err != nil || v != 2 {
		t.Fatalf("UserVersion = %d, %v; want 2", v, err)
	}
	if n := countNotes(t, db); n != 2 {
		t.Fatalf("notes = %d; want 2 (user row + one seed)", n)
	}
}

func TestMigrateRejectsNewerSchemaAndUnorderedSteps(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "app.db"), notesV1, notesV2)

	if err := sqlite.Migrate(t.Context(), db, "", []sqlite.Step{notesV1}); err == nil {
		t.Fatal("Migrate on a newer database succeeded; want an error, not a downgrade")
	}
	if err := sqlite.Migrate(t.Context(), db, "", []sqlite.Step{notesV2, notesV1}); err == nil {
		t.Fatal("Migrate with descending versions succeeded; want an error")
	}
}

func TestWithTxRollsBackOnError(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "app.db"), notesV1)
	boom := errors.New("boom")

	err := sqlite.WithTx(t.Context(), db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES ('doomed')"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx = %v; want the callback error", err)
	}
	if n := countNotes(t, db); n != 0 {
		t.Fatalf("notes = %d after rollback; want 0", n)
	}
}

func TestOpenReadOnlyContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	writer := openMigrated(t, path, notesV1)
	if _, err := writer.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES ('visible')"); err != nil {
		t.Fatal(err)
	}

	ro, err := sqlite.OpenReadOnlyContext(t.Context(), path)
	if err != nil {
		t.Fatalf("OpenReadOnlyContext: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if n := countNotes(t, ro); n != 1 {
		t.Fatalf("reader sees %d notes; want 1", n)
	}
	if _, err := ro.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES ('nope')"); err == nil {
		t.Fatal("write through a read-only handle succeeded")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if db, err := sqlite.OpenReadOnlyContext(canceled, path); !errors.Is(err, context.Canceled) {
		if db != nil {
			_ = db.Close()
		}
		t.Fatalf("OpenReadOnlyContext(canceled) = %v; want context.Canceled", err)
	}

	missing := filepath.Join(t.TempDir(), "absent.db")
	if _, err := sqlite.OpenReadOnly(missing); err == nil {
		t.Fatal("OpenReadOnly on a missing file succeeded")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly created %s", missing)
	}
}
