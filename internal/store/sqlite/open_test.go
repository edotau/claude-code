package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

func TestOpenCreatesParentDirInWALMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "app.db")
	db := openReconciled(t, path, notesBaseDDL)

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

func TestOpenReadOnlyContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	writer := openReconciled(t, path, notesBaseDDL)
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
