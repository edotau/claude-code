package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

const catalogCleanDDL = `
CREATE TABLE docs (
	id INTEGER PRIMARY KEY,
	tag TEXT NOT NULL DEFAULT '--keep',
	body TEXT NOT NULL CHECK (body != '/*keep*/')
);
`

const catalogCommentedDDL = `
-- owner's header; "don't" split (a, b)
CREATE TABLE /* inline 'quote'; note */ IF NOT EXISTS docs (
	id INTEGER PRIMARY KEY, -- trailing apostrophe: isn't drift;
	tag TEXT NOT NULL DEFAULT '--keep', /* block; "quote" */
	body TEXT NOT NULL CHECK (body != '/*keep*/')
);
`

const catalogSpacedFTSAndKeysV1 = `
CREATE TABLE projects (
	org_id TEXT NOT NULL,
	id TEXT NOT NULL,
	PRIMARY KEY (org_id, id)
);
CREATE TABLE docs (
	id INTEGER PRIMARY KEY,
	org_id TEXT NOT NULL,
	proj_id TEXT NOT NULL,
	body TEXT NOT NULL,
	FOREIGN KEY (org_id, proj_id) REFERENCES projects(org_id, id) ON DELETE CASCADE
);
CREATE VIRTUAL TABLE docs_fts USING fts5(body, content = 'docs', content_rowid = 'id');
CREATE TABLE events (
	org_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	msg TEXT NOT NULL,
	PRIMARY KEY (org_id, seq ASC)
);
CREATE TABLE log_desc (
	id INTEGER PRIMARY KEY DESC,
	entry TEXT NOT NULL
);
`

const catalogSpacedFTSAndKeysV2 = `
CREATE TABLE projects (
	org_id TEXT NOT NULL,
	id TEXT NOT NULL,
	PRIMARY KEY (org_id, id)
);
CREATE TABLE docs (
	id INTEGER PRIMARY KEY,
	org_id TEXT NOT NULL,
	proj_id TEXT NOT NULL,
	body TEXT NOT NULL,
	FOREIGN KEY (org_id, proj_id) REFERENCES projects(org_id, id) ON DELETE RESTRICT
);
CREATE VIRTUAL TABLE docs_fts USING fts5(body, content = 'docs', content_rowid = 'id');
CREATE TABLE events (
	org_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	msg TEXT NOT NULL,
	PRIMARY KEY (org_id, seq DESC)
);
CREATE TABLE log_desc (
	id INTEGER PRIMARY KEY DESC,
	entry TEXT NOT NULL
);
`

func TestSchemaHashCommentAndQuoteNormalization(t *testing.T) {
	if got, want := sqlite.SchemaHash(catalogCommentedDDL), sqlite.SchemaHash(catalogCleanDDL); got != want {
		t.Fatalf("SchemaHash(commented)=%s != SchemaHash(clean)=%s", got, want)
	}
	alteredLit := `
CREATE TABLE docs (
	id INTEGER PRIMARY KEY,
	tag TEXT NOT NULL DEFAULT '--changed',
	body TEXT NOT NULL CHECK (body != '/*keep*/')
);`
	if sqlite.SchemaHash(alteredLit) == sqlite.SchemaHash(catalogCleanDDL) {
		t.Fatal("SchemaHash stripped -- inside single-quoted literal; want distinct hash")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "state", "catalog", "catalog.db")
	db := openReconciled(t, path, catalogCommentedDDL)
	if !sqlite.Matches(t.Context(), db, sqlite.Schema{Name: "notes", DDL: catalogCleanDDL, DBPath: path}) {
		t.Fatal("Matches = false between commented and clean DDL")
	}
}

func TestReconcileSpacedFTS5CompositeFKAndDescKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "catalog", "keys.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	initial := sqlite.Schema{Name: "keys", DDL: catalogSpacedFTSAndKeysV1, DBPath: path}
	if err := sqlite.Reconcile(t.Context(), db, initial); err != nil {
		t.Fatalf("Reconcile v1: %v", err)
	}
	seedCatalogFixtureRows(t, db)

	evolved := sqlite.Schema{Name: "keys", DDL: catalogSpacedFTSAndKeysV2, DBPath: path}
	if err := sqlite.Reconcile(t.Context(), db, evolved); err != nil {
		t.Fatalf("Reconcile v1->v2: %v", err)
	}
	if err := sqlite.Reconcile(t.Context(), db, evolved); err != nil {
		t.Fatalf("idempotent Reconcile v2: %v", err)
	}
	if !sqlite.Matches(t.Context(), db, evolved) {
		t.Fatal("Matches = false after composite FK and DESC PK reconcile")
	}
	rep, err := sqlite.Inspect(t.Context(), evolved)
	if err != nil || !rep.InSync || len(rep.Statements) != 0 {
		t.Fatalf("Inspect v2 = (%+v, %v), want InSync with 0 statements", rep, err)
	}
	assertCatalogFixtureRows(t, db)
}

func seedCatalogFixtureRows(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`INSERT INTO projects(org_id, id) VALUES ('org1', 'p1')`,
		`INSERT INTO docs(id, org_id, proj_id, body) VALUES (1, 'org1', 'p1', 'spaced fts5 searchable note')`,
		`INSERT INTO docs_fts(docs_fts) VALUES ('rebuild')`,
		`INSERT INTO events(org_id, seq, msg) VALUES ('org1', 1, 'first'), ('org1', 2, 'second')`,
		`INSERT INTO log_desc(id, entry) VALUES (10, 'alpha')`,
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func assertCatalogFixtureRows(t *testing.T, db *sql.DB) {
	t.Helper()
	var ftsHits int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM docs_fts WHERE docs_fts MATCH 'searchable'`).Scan(&ftsHits); err != nil || ftsHits != 1 {
		t.Fatalf("docs_fts MATCH count = (%d, %v), want 1", ftsHits, err)
	}
	var seqs, entry string
	if err := db.QueryRowContext(t.Context(), `SELECT GROUP_CONCAT(seq, ',') FROM (SELECT seq FROM events WHERE org_id='org1' ORDER BY seq DESC)`).Scan(&seqs); err != nil || seqs != "2,1" {
		t.Fatalf("events seqs = (%q, %v), want 2,1", seqs, err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT entry FROM log_desc WHERE id = 10`).Scan(&entry); err != nil || entry != "alpha" {
		t.Fatalf("log_desc entry = (%q, %v), want alpha", entry, err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM projects WHERE org_id='org1' AND id='p1'`); err == nil {
		t.Fatal("DELETE parent project succeeded under ON DELETE RESTRICT; want FK error")
	}
}
