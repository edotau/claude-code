package instruction

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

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
	db          *sql.DB
	dbPath      string
	root        string
	realRoot    string
	manifest    Manifest
	lexicalMu   sync.Mutex
	lexicalStmt *sql.Stmt
}

type dbStateStamp struct {
	dbModNS  int64
	dbSize   int64
	walModNS int64
	walSize  int64
}

type sourceGlobs struct {
	source string
	globs  []string
}

type cachedDBState struct {
	stamp       dbStateStamp
	root        string
	realRoot    string
	pathsLoaded bool
	pathSources []sourceGlobs
	decodedJSON map[string][]string
	secMu       sync.RWMutex
	bySource    map[string][]Section
	byID        map[SectionID]Section
}

func (c *cachedDBState) sourceSections(src string) ([]Section, bool) {
	if c == nil {
		return nil, false
	}
	c.secMu.RLock()
	secs, ok := c.bySource[src]
	c.secMu.RUnlock()
	return secs, ok
}

func (c *cachedDBState) sectionByID(id SectionID) (Section, bool) {
	if c == nil {
		return Section{}, false
	}
	c.secMu.RLock()
	sec, ok := c.byID[id]
	c.secMu.RUnlock()
	return sec, ok
}

func (c *cachedDBState) storeSections(sources []string, bySrc map[string][]Section, ids []SectionID, byID map[SectionID]Section) {
	if c == nil {
		return
	}
	c.secMu.Lock()
	if c.bySource == nil {
		c.bySource = make(map[string][]Section, len(sources))
	}
	if c.byID == nil {
		c.byID = make(map[SectionID]Section, len(ids))
	}
	for _, src := range sources {
		c.bySource[src] = bySrc[src]
	}
	for _, id := range ids {
		if sec, ok := byID[id]; ok {
			c.byID[id] = sec
		}
	}
	c.secMu.Unlock()
}

var (
	dbStateMu    sync.RWMutex
	dbStateCache = map[string]*cachedDBState{}
)

func statDBState(dbPath string) (dbStateStamp, bool) {
	if dbPath == "" || dbPath == ":memory:" {
		return dbStateStamp{}, false
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return dbStateStamp{}, false
	}
	st := dbStateStamp{dbModNS: info.ModTime().UnixNano(), dbSize: info.Size()}
	if wInfo, err := os.Stat(dbPath + "-wal"); err == nil {
		st.walModNS, st.walSize = wInfo.ModTime().UnixNano(), wInfo.Size()
	}
	return st, true
}

func lookupDBState(dbPath string) (*cachedDBState, dbStateStamp, bool) {
	st, ok := statDBState(dbPath)
	if !ok {
		return nil, dbStateStamp{}, false
	}
	dbStateMu.RLock()
	entry := dbStateCache[dbPath]
	dbStateMu.RUnlock()
	if entry != nil && entry.stamp == st {
		return entry, st, true
	}
	return nil, st, true
}

func storeDBState(dbPath string, entry *cachedDBState) {
	if dbPath == "" || entry == nil {
		return
	}
	dbStateMu.Lock()
	if len(dbStateCache) >= 64 {
		clear(dbStateCache)
	}
	dbStateCache[dbPath] = entry
	dbStateMu.Unlock()
}

func invalidateDBState(dbPath string) {
	if dbPath == "" {
		return
	}
	dbStateMu.Lock()
	delete(dbStateCache, dbPath)
	dbStateMu.Unlock()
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
	cleanDB := ""
	if dbPath != "" && dbPath != ":memory:" {
		cleanDB = filepath.Clean(dbPath)
	}
	idx := &Index{db: db, dbPath: cleanDB, root: root, manifest: m}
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
	cleanDB := ""
	if dbPath != "" && dbPath != ":memory:" {
		cleanDB = filepath.Clean(dbPath)
	}
	idx := &Index{db: db, dbPath: cleanDB, manifest: m}
	if !sqlite.Matches(ctx, db, sqlite.Schema{Name: "instruction", DDL: instructionDDL, DBPath: dbPath}) {
		err = fmt.Errorf("instruction: database schema drift; run claude-code index build")
	}
	if err == nil {
		if cached, st, ok := lookupDBState(cleanDB); cached != nil && cached.root != "" {
			idx.root, idx.realRoot = cached.root, cached.realRoot
		} else {
			if err = db.QueryRowContext(ctx, `SELECT root FROM instruction_meta`).Scan(&idx.root); err == nil && ok {
				idx.realRoot = resolveRealPath(idx.root)
				storeDBState(cleanDB, &cachedDBState{stamp: st, root: idx.root, realRoot: idx.realRoot})
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return idx, nil
}

func (idx *Index) Close() error {
	idx.lexicalMu.Lock()
	stmt := idx.lexicalStmt
	idx.lexicalStmt = nil
	idx.lexicalMu.Unlock()
	var err error
	if stmt != nil {
		err = stmt.Close()
	}
	return errors.Join(err, idx.db.Close())
}

// Detaching maps and slices lets concurrent readers share an immutable selection policy.
func copyManifest(m Manifest) (Manifest, error) {
	if err := validateManifest(m); err != nil {
		return Manifest{}, err
	}
	return cloneManifest(m), nil
}

func cloneManifest(m Manifest) Manifest {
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
	return out
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
