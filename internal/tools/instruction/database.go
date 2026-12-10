package instruction

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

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
	s := sqlite.Schema{Name: "instruction", DDL: instructionDDL, DBPath: dbPath}
	if err := sqlite.Reconcile(ctx, idx.db, s); err != nil {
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
	db, err := sqlite.OpenReadOnlyContext(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	idx := &Index{db: db, manifest: m}
	if !sqlite.Matches(ctx, db, sqlite.Schema{Name: "instruction", DDL: instructionDDL, DBPath: dbPath}) {
		err = fmt.Errorf("instruction: database schema drift; run claude-code index build")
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
	out := Manifest{
		Schema:  m.Schema,
		Enabled: m.Enabled,
		Budgets: maps.Clone(m.Budgets),
	}
	if len(m.Sources) > 0 {
		out.Sources = make([]SourceSpec, len(m.Sources))
		for i, s := range m.Sources {
			out.Sources[i] = SourceSpec{
				Glob: s.Glob, Tier: s.Tier, Scope: s.Scope,
				Priority: cloneIntPtr(s.Priority), Exclude: slices.Clone(s.Exclude),
			}
		}
	}
	if len(m.Overrides) > 0 {
		out.Overrides = make(map[SourcePath]Override, len(m.Overrides))
		for k, o := range m.Overrides {
			out.Overrides[k] = Override{
				Tier: o.Tier, Scope: o.Scope, Priority: cloneIntPtr(o.Priority),
				Paths: slices.Clone(o.Paths), Skip: o.Skip,
			}
		}
	}
	if len(m.Triggers) > 0 {
		out.Triggers = make([]Trigger, len(m.Triggers))
		for i, t := range m.Triggers {
			out.Triggers[i] = Trigger{Commands: slices.Clone(t.Commands), Sections: slices.Clone(t.Sections)}
		}
	}
	return out, nil
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
