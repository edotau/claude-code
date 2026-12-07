// Package codegraph indexes a checkout into SQLite and answers graph queries over it.
package codegraph

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

// extractorVersion changes whenever stored facts would differ for unchanged sources; a change forces a full rebuild.
const extractorVersion = "v2"

const resultSchema = 1

// Meta keys; root lets PruneStaleDBs find databases of checkouts that no longer exist.
const (
	metaExtractor    = "extractor"
	metaToolchain    = "toolchain"
	metaGoModHash    = "gomod_hash"
	metaModule       = "module"
	metaRoot         = "root"
	metaHead         = "head"
	metaCochangeHead = "cochange_head"
	metaSyncedAt     = "synced_at"
	metaDroppedCalls = "dropped_calls"
	metaTruncated    = "truncated"
	metaContext      = "context"
	metaDirty        = "dirty"
)

// File states; excluded marks Go files outside the host build context, which the typed pass never sees (D13).
const (
	stateExact     = "exact"
	stateExtracted = "extracted"
	stateUnparsed  = "unparsed"
	stateExcluded  = "excluded"
)

// files.dropped, packages.dropped and packages.shape_hash extend section 5 so counters survive incremental syncs.
const schemaV1 = `
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);

CREATE TABLE nodes(
  id        INTEGER PRIMARY KEY,
  key       TEXT NOT NULL UNIQUE,
  kind      TEXT NOT NULL,
  name      TEXT NOT NULL,
  lang      TEXT NOT NULL DEFAULT '',
  pkg       INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
  file      INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
  origin    TEXT NOT NULL DEFAULT '',
  path      TEXT NOT NULL DEFAULT '',
  sym_kind  TEXT NOT NULL DEFAULT '',
  recv      TEXT NOT NULL DEFAULT '',
  exported  INTEGER NOT NULL DEFAULT 0,
  line      INTEGER NOT NULL DEFAULT 0,
  end_line  INTEGER NOT NULL DEFAULT 0,
  sig       TEXT NOT NULL DEFAULT '',
  is_test   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX nodes_pkg  ON nodes(pkg, kind);
CREATE INDEX nodes_file ON nodes(file);
CREATE INDEX nodes_name ON nodes(name) WHERE kind = 'symbol';

CREATE TABLE files(
  node      INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  size      INTEGER NOT NULL,
  mtime_ns  INTEGER NOT NULL,
  hash      TEXT NOT NULL,
  lines     INTEGER NOT NULL,
  generated INTEGER NOT NULL DEFAULT 0,
  state     TEXT NOT NULL,
  dropped   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE packages(
  node        INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  src_hash    TEXT NOT NULL,
  api_hash    TEXT NOT NULL,
  typed       INTEGER NOT NULL,
  type_errors INTEGER NOT NULL DEFAULT 0,
  dropped     INTEGER NOT NULL DEFAULT 0,
  shape_hash  TEXT NOT NULL DEFAULT ''
);

CREATE TABLE edges(
  src     INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  dst     INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  kind    TEXT NOT NULL,
  tier    TEXT NOT NULL,
  owner   INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
  line    INTEGER NOT NULL DEFAULT 0,
  count   INTEGER NOT NULL DEFAULT 1,
  via     TEXT NOT NULL DEFAULT '',
  is_test INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX edges_dst   ON edges(dst, kind);
CREATE INDEX edges_src   ON edges(src, kind);
CREATE INDEX edges_owner ON edges(owner);
`

func schemaSteps() []sqlite.Step {
	return []sqlite.Step{{Version: 1, Name: "codegraph v1", SQL: schemaV1}}
}

// dbtx is the query surface shared by *sql.DB and *sql.Tx.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readMeta(ctx context.Context, db dbtx) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT key, value FROM meta")
	if err != nil {
		return nil, fmt.Errorf("read meta: %w", err)
	}
	defer func() { _ = rows.Close() }()
	meta := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		meta[key] = value
	}
	return meta, rows.Err()
}

func writeMeta(ctx context.Context, db dbtx, values map[string]string) error {
	for key, value := range values {
		_, err := db.ExecContext(ctx,
			"INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
		if err != nil {
			return fmt.Errorf("write meta %s: %w", key, err)
		}
	}
	return nil
}

// queryRows runs fn per row so callers never leak a cursor on the single connection.
func queryRows(ctx context.Context, db dbtx, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
