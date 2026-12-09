// Package bank is the memory bank: Markdown notes under memory/ indexed in state/memory/memory.db.
package bank

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// ErrReadOnlyStore is returned when a mutating method is called on an OpenReadOnly bank handle.
var ErrReadOnlyStore = errors.New("bank: write operation on read-only store")

// IndexFile is the generated pointer index Claude Code's own memory loader reads.
const IndexFile = "MEMORY.md"

// isIndexFile reports whether rel is a generated or legacy pointer index rather than a memory note.
func isIndexFile(rel string) bool {
	return rel == IndexFile || rel == "index.md" || rel == "catalog.md"
}

// schemaV1 keys every table by the note's memory-relative path so a moved file keeps its rows (ON UPDATE CASCADE).
// kind: a note names itself in frontmatter; a bank file sits at the top level; anything else is a record, which gets
// a fingerprint row only (no search text, no links) so reports and archives cost nothing at recall time.
const schemaV1 = `
CREATE TABLE docs(
  id          INTEGER PRIMARY KEY,
  path        TEXT NOT NULL UNIQUE,
  name        TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  type        TEXT NOT NULL,
  pinned      INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1)),
  kind        TEXT NOT NULL CHECK(kind IN ('note','bank','record')),
  hash        TEXT NOT NULL,
  size        INTEGER NOT NULL,
  mod_ns      INTEGER NOT NULL,
  indexed_at  TEXT NOT NULL
);
CREATE INDEX docs_hash ON docs(hash);
CREATE VIRTUAL TABLE docs_fts USING fts5(name, description, body, tokenize='porter unicode61');
CREATE TABLE links(
  doc    TEXT NOT NULL REFERENCES docs(path) ON DELETE CASCADE ON UPDATE CASCADE,
  kind   TEXT NOT NULL CHECK(kind IN ('pkg','file','sym','note','run','plan')),
  target TEXT NOT NULL,
  line   INTEGER NOT NULL DEFAULT 0,
  stale  INTEGER NOT NULL DEFAULT 0 CHECK(stale IN (0,1)),
  reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(doc, kind, target)
);
CREATE INDEX links_target ON links(kind, target);
CREATE TABLE doc_scopes(
  doc        TEXT NOT NULL REFERENCES docs(path) ON DELETE CASCADE ON UPDATE CASCADE,
  scope_kind TEXT NOT NULL CHECK(scope_kind IN ('repo','project','keyword')),
  scope_val  TEXT NOT NULL,
  source     TEXT NOT NULL CHECK(source IN ('frontmatter','cwd','codegraph','manual','reflect')),
  at         TEXT NOT NULL,
  PRIMARY KEY(doc, scope_kind, scope_val)
);
CREATE INDEX doc_scopes_lookup ON doc_scopes(scope_kind, scope_val);
`

// schemaV2 tracks link provenance ('note' extracted from note bodies, 'index' migrated from legacy indices) so
// reindexing a note preserves migrated graph edges.
const schemaV2 = `
ALTER TABLE links ADD COLUMN source TEXT NOT NULL DEFAULT 'note';
CREATE INDEX links_source ON links(source);
`

// schemaV3 adds partial indexes over active notes and stale links so graph recall and SessionStart stale counts
// skip archive/report records (~97% of docs rows) instead of scanning the full docs table.
const schemaV3 = `
CREATE INDEX IF NOT EXISTS docs_note_name ON docs(name) WHERE kind = 'note';
CREATE INDEX IF NOT EXISTS docs_note_path ON docs(path) WHERE kind = 'note';
CREATE INDEX IF NOT EXISTS links_stale ON links(doc) WHERE stale = 1;
`

// schemaV4 widens doc_scopes.scope_kind to allow typed feedback categories ('category') alongside repo/project/keyword.
const schemaV4 = `
CREATE TABLE doc_scopes_v4(
  doc        TEXT NOT NULL REFERENCES docs(path) ON DELETE CASCADE ON UPDATE CASCADE,
  scope_kind TEXT NOT NULL CHECK(scope_kind IN ('repo','project','keyword','category')),
  scope_val  TEXT NOT NULL,
  source     TEXT NOT NULL CHECK(source IN ('frontmatter','cwd','codegraph','manual','reflect')),
  at         TEXT NOT NULL,
  PRIMARY KEY(doc, scope_kind, scope_val)
);
INSERT INTO doc_scopes_v4(doc, scope_kind, scope_val, source, at)
  SELECT doc, scope_kind, scope_val, source, at FROM doc_scopes;
DROP TABLE doc_scopes;
ALTER TABLE doc_scopes_v4 RENAME TO doc_scopes;
CREATE INDEX doc_scopes_lookup ON doc_scopes(scope_kind, scope_val);
`

// Store satisfies the read and stale-marking contracts so hooks and flows never import this package.
var (
	_ memo.Store       = (*Store)(nil)
	_ memo.StaleMarker = (*Store)(nil)
)

// Store reads and writes one memory bank: the note files in dir and their index in db.
type Store struct {
	db       *sql.DB
	dir      string
	lockPath string // advisory lock file beside the database; empty for a read-only store
	now      func() time.Time
}

// DefaultPaths returns the bank's notes directory and database path under the harness config and state roots.
func DefaultPaths() (memoryDir, dbPath string) {
	return filepath.Join(paths.ConfigDir(), "memory"), filepath.Join(paths.StateDir(), "memory", "memory.db")
}

// Open opens the bank read-write, creating the database and its schema when absent.
func Open(ctx context.Context, memoryDir, dbPath string) (*Store, error) {
	db, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, err
	}
	steps := []sqlite.Step{
		{Version: 1, Name: "bank v1", SQL: schemaV1},
		{Version: 2, Name: "bank v2 link source", SQL: schemaV2},
		{Version: 3, Name: "bank v3 partial note and stale indexes", SQL: schemaV3},
		{Version: 4, Name: "bank v4 category scopes", SQL: schemaV4},
	}
	if err := sqlite.Migrate(ctx, db, dbPath, steps); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("bank: migrate %s: %w", dbPath, err)
	}
	return &Store{db: db, dir: memoryDir, lockPath: dbPath + ".lock", now: time.Now}, nil
}

// OpenReadOnly opens an existing bank for recall on the prompt path; it never writes or migrates.
func OpenReadOnly(memoryDir, dbPath string) (*Store, error) {
	return OpenReadOnlyContext(context.Background(), memoryDir, dbPath)
}

// OpenReadOnlyContext opens an existing bank read-only with ping and busy waits bounded by ctx.
func OpenReadOnlyContext(ctx context.Context, memoryDir, dbPath string) (*Store, error) {
	db, err := sqlite.OpenReadOnlyContext(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, dir: memoryDir, now: time.Now}, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// Dir returns the notes directory this store indexes.
func (s *Store) Dir() string { return s.dir }

func (s *Store) requireWritable() error {
	if s == nil || s.lockPath == "" {
		return ErrReadOnlyStore
	}
	return nil
}

// stamp is the RFC3339 UTC time written to indexed_at and scope rows.
func (s *Store) stamp() string { return s.now().UTC().Format(time.RFC3339) }
