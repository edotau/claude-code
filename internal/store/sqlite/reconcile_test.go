package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

const (
	ftsBaseDDL = `
CREATE TABLE docs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'note' CHECK(kind IN ('note','rule')),
  slug TEXT GENERATED ALWAYS AS (lower(title)) STORED
);
CREATE TABLE legacy_scratch (id INTEGER PRIMARY KEY, val TEXT);
CREATE TABLE audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT NOT NULL);
CREATE VIRTUAL TABLE docs_fts USING fts5(title, body, content='docs', content_rowid='id');
CREATE TRIGGER docs_ai AFTER INSERT ON docs BEGIN
  INSERT INTO docs_fts(rowid, title, body) VALUES (new.id, new.title, new.body);
  INSERT INTO audit_log(msg) VALUES ('ins:' || new.title);
END;
CREATE TRIGGER docs_ad AFTER DELETE ON docs BEGIN
  INSERT INTO docs_fts(docs_fts, rowid, title, body) VALUES ('delete', old.id, old.title, old.body);
END;`

	ftsEvolvedDDL = `
CREATE TABLE docs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'note' CHECK(kind IN ('note','rule','feedback')),
  slug TEXT GENERATED ALWAYS AS (lower(title)) STORED
);
CREATE TABLE audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT NOT NULL);
CREATE VIRTUAL TABLE docs_fts USING fts5(title, body, content='docs', content_rowid='id');
CREATE TRIGGER docs_ai AFTER INSERT ON docs BEGIN
  INSERT INTO docs_fts(rowid, title, body) VALUES (new.id, new.title, new.body);
  INSERT INTO audit_log(msg) VALUES ('ins:' || new.title);
END;
CREATE TRIGGER docs_ad AFTER DELETE ON docs BEGIN
  INSERT INTO docs_fts(docs_fts, rowid, title, body) VALUES ('delete', old.id, old.title, old.body);
END;`
)

func TestReconcileRebuildPreservesSequenceGeneratedFTSAndTriggers(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state", "docs", "docs.db")
	db := openReconciled(t, path, ftsBaseDDL)

	for _, title := range []string{"Alpha", "Beta"} {
		if _, err := db.ExecContext(ctx, "INSERT INTO docs (title, body, kind) VALUES (?, ?, 'note')", title, "searchable-"+title); err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM docs WHERE title = 'Beta'"); err != nil {
		t.Fatalf("delete Beta to advance sqlite_sequence: %v", err)
	}

	evolved := sqlite.Schema{Name: "docs", DDL: ftsEvolvedDDL, DBPath: path}
	if err := sqlite.Reconcile(ctx, db, evolved); err != nil {
		t.Fatalf("Reconcile evolved: %v", err)
	}
	if !sqlite.Matches(ctx, db, evolved) {
		t.Fatal("Matches = false after evolved reconcile")
	}
	if rep, err := sqlite.Inspect(ctx, evolved); err != nil || !rep.InSync {
		t.Fatalf("Inspect = (%+v, %v), want InSync=true", rep, err)
	}

	// Verify sqlite_sequence preserved (> 2) and retained trigger still fires on new insert.
	res, err := db.ExecContext(ctx, "INSERT INTO docs (title, body, kind) VALUES ('Gamma', 'fresh-feedback', 'feedback')")
	if err != nil {
		t.Fatalf("insert post-rebuild: %v", err)
	}
	if id, err := res.LastInsertId(); err != nil || id <= 2 {
		t.Fatalf("LastInsertId = %d (%v), want > 2 (sqlite_sequence preserved)", id, err)
	}
	var ftsHits, logCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM docs_fts WHERE docs_fts MATCH 'Alpha OR Gamma'").Scan(&ftsHits); err != nil || ftsHits != 2 {
		t.Fatalf("FTS5 hits = %d (%v), want 2", ftsHits, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log WHERE msg = 'ins:Gamma'").Scan(&logCount); err != nil || logCount != 1 {
		t.Fatalf("retained trigger audit_log count = %d (%v), want 1", logCount, err)
	}
}
