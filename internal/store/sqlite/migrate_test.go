package sqlite_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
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
