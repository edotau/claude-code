package instruction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

const instructionDDL = `
CREATE TABLE instruction_meta(root TEXT NOT NULL);
CREATE TABLE instruction_files(source TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime INTEGER NOT NULL);
CREATE TABLE instruction_sections(
  num INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE,
  source TEXT NOT NULL REFERENCES instruction_files(source) ON DELETE CASCADE,
  heading TEXT NOT NULL, title TEXT NOT NULL, body TEXT NOT NULL, paths TEXT NOT NULL, scope TEXT NOT NULL
);
CREATE INDEX instruction_source ON instruction_sections(source);
CREATE VIRTUAL TABLE instruction_fts USING fts5(heading, body, tokenize='porter unicode61');
CREATE TRIGGER instruction_delete AFTER DELETE ON instruction_sections BEGIN
  DELETE FROM instruction_fts WHERE rowid=old.num;
END;
CREATE TRIGGER instruction_insert AFTER INSERT ON instruction_sections BEGIN
  INSERT INTO instruction_fts(rowid, heading, body) VALUES(new.num, new.heading, new.body);
END;
`

type Index struct {
	db       *sql.DB
	root     string
	manifest Manifest
}

func Open(ctx context.Context, root, dbPath string, manifest Manifest) (*Index, error) {
	m, err := copyManifest(manifest)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	db, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, err
	}
	idx := &Index{db: db, root: root, manifest: m}
	if err := idx.prepare(ctx, dbPath); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return idx, nil
}

func (idx *Index) prepare(ctx context.Context, dbPath string) error {
	steps := []sqlite.Step{{Version: 1, Name: "instruction sections", SQL: instructionDDL}}
	if err := sqlite.Migrate(ctx, idx.db, dbPath, steps); err != nil {
		return err
	}
	return sqlite.WithTx(ctx, idx.db, func(tx *sql.Tx) error {
		var root string
		err := tx.QueryRowContext(ctx, `SELECT root FROM instruction_meta`).Scan(&root)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `INSERT INTO instruction_meta(root) VALUES(?)`, idx.root)
			return err
		}
		if err == nil && root != idx.root {
			return fmt.Errorf("instruction: database belongs to %s, not %s", root, idx.root)
		}
		return err
	})
}

// A read-only handle needs no corpus access, so prompt selection cannot refresh or rewrite source files.
func OpenReadOnly(ctx context.Context, dbPath string, manifest Manifest) (*Index, error) {
	m, err := copyManifest(manifest)
	if err != nil {
		return nil, err
	}
	db, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	idx := &Index{db: db, manifest: m}
	version, err := sqlite.UserVersion(ctx, db)
	if err == nil && version != 1 {
		err = fmt.Errorf("instruction: database schema %d, want 1", version)
	}
	if err == nil {
		err = db.QueryRowContext(ctx, `SELECT root FROM instruction_meta`).Scan(&idx.root)
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return idx, nil
}

func (idx *Index) Close() error { return idx.db.Close() }

// Detaching maps and slices lets concurrent readers share an immutable selection policy.
func copyManifest(m Manifest) (Manifest, error) {
	if err := validateManifest(m); err != nil {
		return Manifest{}, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return Manifest{}, err
	}
	var copy Manifest
	err = json.Unmarshal(raw, &copy)
	return copy, err
}
