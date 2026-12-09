package sqlite_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

const (
	notesBaseDDL = `
CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'a' CHECK(kind IN ('a','b'))
);
CREATE INDEX idx_notes_kind ON notes(kind);`

	notesAddedColDDL = `
CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'a' CHECK(kind IN ('a','b')),
  tag TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_notes_kind ON notes(kind);`

	notesWidenedCheckDDL = `
CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'a' CHECK(kind IN ('a','b','c')),
  tag TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_notes_kind ON notes(kind);`
)

func openReconciled(t *testing.T, path, ddl string) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Reconcile(t.Context(), db, sqlite.Schema{Name: "notes", DDL: ddl, DBPath: path}); err != nil {
		t.Fatalf("Reconcile: %v", err)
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

func readIndex(t *testing.T, path string) sqlite.MigrationIndex {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index %s: %v", path, err)
	}
	var idx sqlite.MigrationIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	return idx
}

func TestReconcileBaselineDriftBackupAndIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "notes", "notes.db")
	db := openReconciled(t, path, notesBaseDDL)
	if _, err := db.ExecContext(t.Context(), "INSERT INTO notes (body, kind) VALUES ('user data', 'a')"); err != nil {
		t.Fatal(err)
	}

	// Drift 1: additive column emits ALTER TABLE ADD COLUMN, backs up DB, and logs step SQL in state/migrations/notes/.
	addSchema := sqlite.Schema{Name: "notes", DDL: notesAddedColDDL, DBPath: path}
	if err := sqlite.Reconcile(t.Context(), db, addSchema); err != nil {
		t.Fatalf("Reconcile add col: %v", err)
	}
	idxPath := filepath.Join(dir, "state", "migrations", "notes", "index.json")
	idx := readIndex(t, idxPath)
	if idx.CurrentSeq != 2 || idx.Entries[1].Kind != "migrate" || idx.Entries[1].StepFile == "" {
		t.Fatalf("index after add col = %+v", idx)
	}
	if _, err := os.Stat(path + ".bak-" + idx.Entries[0].ToHash); err != nil {
		t.Fatalf("missing pre-migration backup: %v", err)
	}

	// Drift 2: widened CHECK triggers 12-step table rebuild preserving rows and recreating indexes.
	wideSchema := sqlite.Schema{Name: "notes", DDL: notesWidenedCheckDDL, DBPath: path}
	if err := sqlite.Reconcile(t.Context(), db, wideSchema); err != nil {
		t.Fatalf("Reconcile widen check: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO notes (body, kind, tag) VALUES ('third', 'c', 'ok')"); err != nil {
		t.Fatalf("widened CHECK rejected 'c': %v", err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM notes").Scan(&count); err != nil || count != 2 {
		t.Fatalf("rows after rebuild = %d (%v), want 2", count, err)
	}
	if err := sqlite.Reconcile(t.Context(), db, wideSchema); err != nil {
		t.Fatalf("idempotent Reconcile: %v", err)
	}
	if !sqlite.MatchesSchema(t.Context(), db, notesWidenedCheckDDL) {
		t.Fatal("MatchesSchema = false after reconcile")
	}
	rep, err := sqlite.Inspect(t.Context(), wideSchema)
	if err != nil || !rep.InSync || rep.Seq != 3 {
		t.Fatalf("Inspect = %+v, err=%v; want in_sync seq 3", rep, err)
	}
	stepRaw, err := os.ReadFile(filepath.Join(dir, "state", "migrations", "notes", readIndex(t, idxPath).Entries[2].StepFile))
	if err != nil || !strings.Contains(string(stepRaw), "CREATE TABLE") || !strings.Contains(string(stepRaw), "idx_notes_kind") {
		t.Fatalf("rebuild step sql = (%q, %v)", stepRaw, err)
	}
}

func TestReconcileRejectsInvalidSchema(t *testing.T) {
	db, err := sqlite.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := sqlite.Reconcile(t.Context(), db, sqlite.Schema{}); err == nil {
		t.Fatal("empty Schema succeeded; want error")
	}
	if err := sqlite.Reconcile(t.Context(), db, sqlite.Schema{Name: "bad", DDL: "NOT VALID SQL"}); err == nil {
		t.Fatal("invalid DDL succeeded; want error")
	}
}

func TestDoubleQuotedLiteralCaseAndReadOnlyOutOfBandDrift(t *testing.T) {
	upper := `CREATE TABLE t (id INTEGER PRIMARY KEY); CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT "Foo"; END;`
	lower := `CREATE TABLE t (id INTEGER PRIMARY KEY); CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT "foo"; END;`
	if sqlite.SchemaHash(upper) == sqlite.SchemaHash(lower) {
		t.Fatal("SchemaHash folded double-quoted literal case; want distinct hashes")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "state", "notes", "notes.db")
	db := openReconciled(t, path, notesWidenedCheckDDL)
	wideSchema := sqlite.Schema{Name: "notes", DDL: notesWidenedCheckDDL, DBPath: path}
	if !sqlite.Matches(t.Context(), db, wideSchema) {
		t.Fatal("Matches = false immediately after reconcile")
	}
	if _, err := db.ExecContext(t.Context(), "DROP INDEX idx_notes_kind"); err != nil {
		t.Fatalf("out-of-band DROP INDEX: %v", err)
	}
	if sqlite.Matches(t.Context(), db, wideSchema) {
		t.Fatal("Matches = true after out-of-band DDL; want false")
	}
	if sqlite.MatchesSchema(t.Context(), db, notesWidenedCheckDDL) {
		t.Fatal("MatchesSchema = true after out-of-band DDL; want false")
	}
}
