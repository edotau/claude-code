package codegraph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// Index is one checkout's graph database; it implements graph.Querier and graph.Resolver.
type Index struct {
	db        *sql.DB
	root      string
	dbPath    string
	repoDir   string
	readOnly  bool
	module    string
	rulesData []byte

	rulesOnce   sync.Once
	ownRules    graph.Rules
	hasOwnRules bool
}

var (
	_ graph.Querier  = (*Index)(nil)
	_ graph.Resolver = (*Index)(nil)
)

// Open opens the checkout's database, seeding a new lane database from the newest sibling of the same repository.
func Open(ctx context.Context, root, stateDir string) (*Index, error) {
	canonical, err := fsx.Canonical(root)
	if err != nil {
		return nil, err
	}
	if stateDir == "" {
		return OpenMemory(ctx, canonical)
	}
	dbPath, repoDir, _, err := paths.GraphDBPath(stateDir, canonical)
	if err != nil {
		// Outside git there is no stable repository namespace, so the index lives for one process.
		return OpenMemory(ctx, canonical)
	}
	if _, statErr := os.Stat(dbPath); errors.Is(statErr, os.ErrNotExist) {
		seedDB(ctx, repoDir, dbPath)
	}
	db, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, err
	}
	idx := &Index{db: db, root: canonical, dbPath: dbPath, repoDir: repoDir}
	if err := idx.prepare(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// A seeded copy carries the base checkout's root; claim it now so pruning judges this file by this checkout.
	if err := writeMeta(ctx, db, map[string]string{metaRoot: canonical}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return idx, nil
}

// OpenReadOnly never creates or writes a database; a checkout without one answers from an empty memory index.
func OpenReadOnly(ctx context.Context, root, stateDir string) (*Index, error) {
	canonical, err := fsx.Canonical(root)
	if err != nil {
		return nil, err
	}
	dbPath, repoDir, _, err := paths.GraphDBPath(stateDir, canonical)
	if err != nil || stateDir == "" {
		return openEmptyReadOnly(ctx, canonical)
	}
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return openEmptyReadOnly(ctx, canonical)
	}
	db, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	if !sqlite.Matches(ctx, db, sqlite.Schema{Name: "codegraph", DDL: graphSchema, DBPath: dbPath}) {
		_ = db.Close()
		return openEmptyReadOnly(ctx, canonical)
	}
	idx := &Index{db: db, root: canonical, dbPath: dbPath, repoDir: repoDir, readOnly: true}
	idx.loadModule(ctx)
	return idx, nil
}

func openEmptyReadOnly(ctx context.Context, canonical string) (*Index, error) {
	idx, err := OpenMemory(ctx, canonical)
	if err != nil {
		return nil, err
	}
	idx.readOnly = true
	return idx, nil
}

// OpenMemory indexes a root for the life of the process; used outside git.
func OpenMemory(ctx context.Context, root string) (*Index, error) {
	canonical, err := fsx.Canonical(root)
	if err != nil {
		return nil, err
	}
	db, err := sqlite.OpenMemory()
	if err != nil {
		return nil, err
	}
	idx := &Index{db: db, root: canonical}
	if err := idx.prepare(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return idx, nil
}

func (idx *Index) prepare(ctx context.Context) error {
	if err := sqlite.Reconcile(ctx, idx.db, sqlite.Schema{Name: "codegraph", DDL: graphSchema, DBPath: idx.dbPath}); err != nil {
		return err
	}
	idx.loadModule(ctx)
	return nil
}

func (idx *Index) loadModule(ctx context.Context) {
	// A missing row leaves module empty; the next sync fills it.
	_ = idx.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaModule).Scan(&idx.module)
}

// Close releases the database handle.
func (idx *Index) Close() error {
	if idx == nil || idx.db == nil {
		return nil
	}
	return idx.db.Close()
}

// Root returns the canonical checkout path this index covers.
func (idx *Index) Root() string { return idx.root }

// SetRulesData supplies rule-file bytes read elsewhere (standard input) for check, view and split.
func (idx *Index) SetRulesData(data []byte) { idx.rulesData = slices.Clone(data) }

// seedDB copies the newest valid sibling so content hashes leave most files unchanged; failure means a cold start.
func seedDB(ctx context.Context, repoDir, dbPath string) {
	for _, candidate := range siblingDBs(repoDir, dbPath) {
		if !validDB(ctx, candidate) {
			continue
		}
		if err := copyDB(ctx, candidate, dbPath); err != nil {
			continue
		}
		// A database published first by another process is that process's to judge, so it is never removed here.
		return
	}
}

// siblingDBs lists the other databases of one repository folder, newest first.
func siblingDBs(repoDir, keep string) []string {
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return nil
	}
	type stamped struct {
		path  string
		mtime int64
	}
	var found []stamped
	for _, entry := range entries {
		full := filepath.Join(repoDir, entry.Name())
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".db") || full == keep {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		found = append(found, stamped{full, info.ModTime().UnixNano()})
	}
	slices.SortFunc(found, func(a, b stamped) int {
		if a.mtime != b.mtime {
			return int(min(max(b.mtime-a.mtime, -1), 1))
		}
		return strings.Compare(a.path, b.path)
	})
	result := make([]string, 0, len(found))
	for _, f := range found {
		result = append(result, f.path)
	}
	return result
}

func validDB(ctx context.Context, path string) bool {
	_, ok := dbRoot(ctx, path)
	return ok
}

// dbRoot reads meta.root from a database of the current schema without writing to it.
func dbRoot(ctx context.Context, path string) (string, bool) {
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = db.Close() }()
	if !sqlite.Matches(ctx, db, sqlite.Schema{Name: "codegraph", DDL: graphSchema, DBPath: path}) {
		return "", false
	}
	var root string
	err = db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaRoot).Scan(&root)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	return root, true
}

// copyDB publishes a consistent snapshot of src at dst; a dst that already exists is kept and reported as an error.
func copyDB(ctx context.Context, src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(dst), ".seed-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	temp := filepath.Join(dir, "seed.db")
	if err := sqlite.Snapshot(ctx, src, temp); err != nil {
		return err
	}
	if !validDB(ctx, temp) {
		return fmt.Errorf("seed from %s is not a current index", src)
	}
	// Link fails when dst exists, so a database another process created meanwhile is never replaced.
	return os.Link(temp, dst)
}

// PruneStaleDBs removes sibling databases whose checkout no longer exists; unreadable or busy files are left alone.
func PruneStaleDBs(repoDir, keepDBPath string) int {
	ctx := context.Background()
	removed := 0
	for _, candidate := range siblingDBs(repoDir, keepDBPath) {
		root, ok := dbRoot(ctx, candidate)
		if !ok || root == "" {
			continue
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.Remove(candidate); err != nil {
			continue
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			_ = os.Remove(candidate + suffix)
		}
		removed++
	}
	return removed
}

func (idx *Index) requireWritable() error {
	if idx.readOnly {
		return fmt.Errorf("codegraph: index for %s is open read-only", idx.root)
	}
	return nil
}
