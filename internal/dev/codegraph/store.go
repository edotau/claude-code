// Package codegraph builds an incremental SQLite dependency and co-change graph for worktree partitioning.
package codegraph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/sqlite"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// DefaultMaxSyncFiles is the SyncWith file cap when SyncOpts.MaxFiles is zero.
const DefaultMaxSyncFiles = 20000

const (
	graphBusyWait = 2 * time.Second
	edgeImport    = "import"
	edgeTestImp   = "test_import"
	edgeSymRef    = "symbol_ref"
	edgeSideEff   = "side_effect"
)

// ErrRuntime marks infrastructure, SQLite, or filesystem errors from codegraph operations.
var ErrRuntime = errors.New("codegraph")

// Graph holds an open SQLite-backed code graph for one repository checkout.
type Graph struct {
	root       string
	dbPath     string
	module     string
	db         *sql.DB
	extractors []Extractor
	truncated  int
}

// SyncOpts tunes SyncWith; the zero value indexes up to 20,000 files and refreshes git co-change.
type SyncOpts struct {
	SkipCochange bool
	MaxFiles     int
}

// SyncStats summarizes one incremental Sync pass.
type SyncStats struct {
	TotalFiles      int
	ParsedFiles     int
	DeletedFiles    int
	CochangeUpdated bool
	Truncated       bool
}

// DBPath returns the SQLite cache path for repoRoot under StateDir/codegraph.
func DBPath(repoRoot string) string {
	canon := paths.Canon(repoRoot)
	key := textutil.SHA256Hex([]byte(canon))[:16]
	return filepath.Join(paths.StateDir(), "codegraph", key+".db")
}

// Open opens or initializes the SQLite codegraph for repoRoot under StateDir/codegraph.
func Open(ctx context.Context, repoRoot string) (*Graph, error) {
	canon, err := validateRoot(repoRoot)
	if err != nil {
		return nil, err
	}
	dbPath := DBPath(canon)
	db, err := sqlite.Open(dbPath, sqlite.Options{Busy: graphBusyWait})
	if err != nil {
		return nil, fmt.Errorf("%w open: %w", ErrRuntime, err)
	}
	return initGraph(ctx, canon, dbPath, db)
}

// OpenMemory opens an ephemeral in-memory SQLite codegraph for repoRoot without touching StateDir.
func OpenMemory(ctx context.Context, repoRoot string) (*Graph, error) {
	canon, err := validateRoot(repoRoot)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("%w open memory: %w", ErrRuntime, err)
	}
	db.SetMaxOpenConns(1)
	return initGraph(ctx, canon, ":memory:", db)
}

func validateRoot(repoRoot string) (string, error) {
	fi, err := os.Lstat(repoRoot)
	if err != nil {
		return "", fmt.Errorf("%w root: %w", ErrRuntime, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w root %q is not a directory", ErrRuntime, repoRoot)
	}
	return paths.Canon(repoRoot), nil
}

func initGraph(ctx context.Context, canon, dbPath string, db *sql.DB) (*Graph, error) {
	if _, err := sqlite.Migrate(ctx, db, graphSteps, sqlite.MigrateOptions{Name: "codegraph"}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%w migrate: %w", ErrRuntime, err)
	}
	return &Graph{
		root:       canon,
		dbPath:     dbPath,
		module:     ModulePath(canon),
		db:         db,
		extractors: []Extractor{GoExtractor{}},
	}, nil
}

// Close closes the underlying SQLite connection.
func (g *Graph) Close() error {
	if g == nil || g.db == nil {
		return nil
	}
	return g.db.Close()
}

var graphSteps = []sqlite.Step{{Name: "codegraph v1", Up: graphV1}}

const graphV1SQL = `
CREATE TABLE IF NOT EXISTS meta(
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS files(
	path TEXT PRIMARY KEY,
	pkg TEXT NOT NULL,
	mtime_ns INTEGER NOT NULL,
	size INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS symbols(
	file TEXT NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	exported INTEGER NOT NULL,
	line INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_symbols_file ON symbols(file);
CREATE TABLE IF NOT EXISTS edges(
	src_file TEXT NOT NULL,
	dst_pkg TEXT NOT NULL,
	kind TEXT NOT NULL,
	label TEXT NOT NULL,
	weight REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_edges_src ON edges(src_file);
CREATE INDEX IF NOT EXISTS idx_edges_dst ON edges(dst_pkg, kind);
CREATE TABLE IF NOT EXISTS cochange(
	file_a TEXT NOT NULL,
	file_b TEXT NOT NULL,
	count INTEGER NOT NULL,
	PRIMARY KEY(file_a, file_b)
);
`

func graphV1(tx *sql.Tx) (string, error) {
	_, err := tx.ExecContext(context.Background(), graphV1SQL)
	return "codegraph tables", err
}

type fileStamp struct {
	mtimeNs int64
	size    int64
}

type workFile struct {
	rel     string
	mtimeNs int64
	size    int64
}

// Sync incrementally updates the graph for added, modified, or deleted repository files and git co-change.
func (g *Graph) Sync(ctx context.Context) (SyncStats, error) {
	return g.SyncWith(ctx, SyncOpts{})
}

// SyncWith incrementally updates the graph under opts (bounded file cap and optional co-change skip).
func (g *Graph) SyncWith(ctx context.Context, opts SyncOpts) (SyncStats, error) {
	var stats SyncStats
	g.module = ModulePath(g.root)
	listed, err := repoFiles(ctx, g.root)
	if err != nil {
		return stats, err
	}
	var capped []string
	capped, stats.Truncated = g.capFiles(listed, opts.MaxFiles)
	stats.TotalFiles = len(capped)
	changed, deleted, forceAll, err := g.pendingFiles(ctx, capped, listed[len(capped):])
	if err != nil {
		return stats, err
	}
	stats.ParsedFiles, stats.DeletedFiles = len(changed), len(deleted)
	facts, err := g.extractBatch(ctx, changed)
	if err != nil {
		return stats, fmt.Errorf("%w extract: %w", ErrRuntime, err)
	}
	if len(changed) > 0 || len(deleted) > 0 || forceAll {
		if err := g.commitSync(ctx, deleted, facts); err != nil {
			return stats, fmt.Errorf("%w commit: %w", ErrRuntime, err)
		}
	}
	if !opts.SkipCochange {
		updated, err := g.syncCochange(ctx)
		if err != nil {
			return stats, fmt.Errorf("%w cochange: %w", ErrRuntime, err)
		}
		stats.CochangeUpdated = updated
	}
	return stats, nil
}

// pendingFiles diffs listed against stored stamps (forceAll: module changed); beyondCap rows are never purged.
func (g *Graph) pendingFiles(ctx context.Context, listed, beyondCap []string) (changed []workFile, deleted []string, forceAll bool, err error) {
	stored, err := g.storedStamps(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%w stored stamps: %w", ErrRuntime, err)
	}
	forceAll = g.moduleChanged(ctx)
	changed, deleted, err = diffFiles(g.root, listed, stored, forceAll)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%w stat: %w", ErrRuntime, err)
	}
	if len(beyondCap) > 0 {
		cut := make(map[string]bool, len(beyondCap))
		for _, rel := range beyondCap {
			cut[rel] = true
		}
		deleted = slices.DeleteFunc(deleted, func(p string) bool { return cut[p] })
	}
	return changed, deleted, forceAll, nil
}

// capFiles truncates listed to max (default DefaultMaxSyncFiles), records g.truncated and reports whether it cut.
func (g *Graph) capFiles(listed []string, max int) ([]string, bool) {
	if max <= 0 {
		max = DefaultMaxSyncFiles
	}
	g.truncated = 0
	if len(listed) <= max {
		return listed, false
	}
	g.truncated = max
	return listed[:max], true
}

func (g *Graph) moduleChanged(ctx context.Context) bool {
	var old string
	if err := g.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'module'`).Scan(&old); err != nil {
		return true
	}
	return old != g.module
}

func (g *Graph) storedStamps(ctx context.Context) (map[string]fileStamp, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT path, mtime_ns, size FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]fileStamp{}
	for rows.Next() {
		var p string
		var st fileStamp
		if err := rows.Scan(&p, &st.mtimeNs, &st.size); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

func diffFiles(root string, listed []string, stored map[string]fileStamp, forceAll bool) ([]workFile, []string, error) {
	present := make(map[string]bool, len(listed))
	var changed []workFile
	for _, rel := range listed {
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, nil, err
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		present[rel] = true
		st := fileStamp{mtimeNs: fi.ModTime().UnixNano(), size: fi.Size()}
		if !forceAll {
			if prev, ok := stored[rel]; ok && prev == st {
				continue
			}
		}
		changed = append(changed, workFile{rel: rel, mtimeNs: st.mtimeNs, size: st.size})
	}
	var deleted []string
	for p := range stored {
		if !present[p] {
			deleted = append(deleted, p)
		}
	}
	slices.Sort(deleted)
	return changed, deleted, nil
}

func (g *Graph) extractBatch(ctx context.Context, files []workFile) ([]FileFacts, error) {
	if len(files) == 0 {
		return nil, nil
	}
	limit := max(runtime.GOMAXPROCS(0), 1)
	return parallel.Map(ctx, files, limit, func(ctx context.Context, wf workFile) (FileFacts, error) {
		base := FileFacts{Path: wf.rel, Pkg: path.Dir(wf.rel), MtimeNs: wf.mtimeNs, Size: wf.size}
		abs := filepath.Join(g.root, filepath.FromSlash(wf.rel))
		for _, ex := range g.extractors {
			if !ex.Supports(wf.rel) {
				continue
			}
			got, err := ex.Extract(ctx, abs, wf.rel, g.module)
			if err != nil {
				if ctx.Err() != nil {
					return base, ctx.Err()
				}
				return base, nil // unparseable source stays indexed by path/cochange without failing sync
			}
			got.Path, got.Pkg, got.MtimeNs, got.Size = wf.rel, path.Dir(wf.rel), wf.mtimeNs, wf.size
			return got, nil
		}
		return base, nil
	})
}

func (g *Graph) commitSync(ctx context.Context, deleted []string, facts []FileFacts) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range deleted {
		if err := deleteFileRows(ctx, tx, p); err != nil {
			return err
		}
	}
	for _, f := range facts {
		if err := upsertFileRows(ctx, tx, f); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('module', ?)`, g.module); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteFileRows(ctx context.Context, tx *sql.Tx, p string) error {
	for _, q := range []string{
		`DELETE FROM files WHERE path = ?`,
		`DELETE FROM symbols WHERE file = ?`,
		`DELETE FROM edges WHERE src_file = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, p); err != nil {
			return err
		}
	}
	return nil
}

func upsertFileRows(ctx context.Context, tx *sql.Tx, f FileFacts) error {
	if err := deleteFileRows(ctx, tx, f.Path); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO files(path, pkg, mtime_ns, size) VALUES(?, ?, ?, ?)`,
		f.Path, f.Pkg, f.MtimeNs, f.Size); err != nil {
		return err
	}
	for _, s := range f.Symbols {
		exp := 0
		if s.Exported {
			exp = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO symbols(file, name, kind, exported, line) VALUES(?, ?, ?, ?, ?)`,
			f.Path, s.Name, s.Kind, exp, s.Line); err != nil {
			return err
		}
	}
	for _, e := range f.Edges {
		if _, err := tx.ExecContext(ctx, `INSERT INTO edges(src_file, dst_pkg, kind, label, weight) VALUES(?, ?, ?, ?, ?)`,
			f.Path, e.DstPkg, e.Kind, e.Label, e.Weight); err != nil {
			return err
		}
	}
	return nil
}

// SubtreeContracts builds wire.SubtreeContract rows for files and their reverse importers from the graph.
func (g *Graph) SubtreeContracts(ctx context.Context, files []string) ([]wire.SubtreeContract, error) {
	byDir := map[string]*wire.SubtreeContract{}
	fileSet := map[string]bool{}
	for _, f := range files {
		if !isProdGo(f) {
			continue
		}
		fileSet[f] = true
		dir := path.Dir(f)
		c := byDir[dir]
		if c == nil {
			c = &wire.SubtreeContract{Path: dir}
			byDir[dir] = c
		}
		c.KeyFiles = append(c.KeyFiles, f)
	}
	if len(byDir) == 0 {
		return nil, nil
	}
	if err := g.fillContractsFromDB(ctx, fileSet, byDir); err != nil {
		return nil, err
	}
	out := make([]wire.SubtreeContract, 0, len(byDir))
	touched := slices.Sorted(maps.Keys(byDir))
	for _, dir := range touched {
		c := byDir[dir]
		slices.Sort(c.KeyFiles)
		slices.Sort(c.Interface)
		c.Interface = slices.Compact(c.Interface)
		slices.Sort(c.SideEffects)
		c.SideEffects = slices.Compact(c.SideEffects)
		out = append(out, *c)
	}
	importers, err := g.importerContracts(ctx, touched)
	if err != nil {
		return nil, err
	}
	out = append(out, importers...)
	if g.truncated > 0 {
		out = append(out, wire.SubtreeContract{
			Path:        "(partial)",
			Summary:     fmt.Sprintf("codegraph sync stopped at %d files; index is incomplete", g.truncated),
			Interface:   []string{"None"},
			SideEffects: []string{"None"},
		})
	}
	return out, nil
}

func (g *Graph) fillContractsFromDB(ctx context.Context, fileSet map[string]bool, byDir map[string]*wire.SubtreeContract) error {
	rows, err := g.db.QueryContext(ctx, `SELECT file, name FROM symbols WHERE exported = 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file, name string
		if err := rows.Scan(&file, &name); err != nil {
			return err
		}
		if fileSet[file] {
			byDir[path.Dir(file)].Interface = append(byDir[path.Dir(file)].Interface, "["+file+":"+name+"]")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	erows, err := g.db.QueryContext(ctx, `SELECT src_file, label FROM edges WHERE kind = ?`, edgeSideEff)
	if err != nil {
		return err
	}
	defer erows.Close()
	for erows.Next() {
		var file, label string
		if err := erows.Scan(&file, &label); err != nil {
			return err
		}
		if fileSet[file] {
			byDir[path.Dir(file)].SideEffects = append(byDir[path.Dir(file)].SideEffects, label)
		}
	}
	return erows.Err()
}

func (g *Graph) importerContracts(ctx context.Context, touched []string) ([]wire.SubtreeContract, error) {
	if g.module == "" || len(touched) == 0 {
		return nil, nil
	}
	hits, err := g.queryImporterHits(ctx, touched)
	if err != nil {
		return nil, err
	}
	out := make([]wire.SubtreeContract, 0, len(hits))
	for _, dir := range slices.Sorted(maps.Keys(hits)) {
		h := hits[dir]
		out = append(out, wire.SubtreeContract{
			Path:        dir,
			Summary:     "imports " + strings.Join(slices.Sorted(maps.Keys(h.pkgs)), ", "),
			KeyFiles:    dedupStrings(h.files),
			Interface:   []string{"None"},
			SideEffects: []string{"None"},
		})
	}
	return out, nil
}

type importerHit struct {
	files []string
	pkgs  map[string]bool
}

func (g *Graph) queryImporterHits(ctx context.Context, touched []string) (map[string]*importerHit, error) {
	touchedSet := make(map[string]bool, len(touched))
	for _, d := range touched {
		touchedSet[d] = true
	}
	rows, err := g.db.QueryContext(ctx, `SELECT src_file, dst_pkg FROM edges WHERE kind = ?`, edgeImport)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := map[string]*importerHit{}
	for rows.Next() {
		var srcFile, dstPkg string
		if err := rows.Scan(&srcFile, &dstPkg); err != nil {
			return nil, err
		}
		srcDir := path.Dir(srcFile)
		if !touchedSet[dstPkg] || touchedSet[srcDir] || !isProdGo(srcFile) {
			continue
		}
		h := hits[srcDir]
		if h == nil {
			h = &importerHit{pkgs: map[string]bool{}}
			hits[srcDir] = h
		}
		h.files = append(h.files, srcFile)
		h.pkgs[path.Join(g.module, dstPkg)] = true
	}
	return hits, rows.Err()
}

func dedupStrings(ss []string) []string {
	slices.Sort(ss)
	return slices.Compact(ss)
}

func isProdGo(rel string) bool {
	return strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") && !isTestdataPath(rel)
}

func isTestdataPath(rel string) bool {
	return rel == "testdata" || strings.HasPrefix(rel, "testdata/") || strings.Contains(rel, "/testdata/")
}

// repoFiles lists non-ignored files under root using git ls-files, falling back to WalkDir outside a git repo.
func repoFiles(ctx context.Context, root string) ([]string, error) {
	listed, err := proc.GitNUL(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err == nil {
		return cleanListedFiles(listed), nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	return walkRepoFiles(root)
}

func cleanListedFiles(listed []string) []string {
	out := make([]string, 0, len(listed))
	for _, name := range listed {
		name = path.Clean(filepath.ToSlash(name))
		if name != "" && name != "." && !skipWalkName(name) {
			out = append(out, name)
		}
	}
	return dedupStrings(out)
}

func walkRepoFiles(root string) ([]string, error) {
	var out []string
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirName(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if rel, rerr := filepath.Rel(root, p); rerr == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(out)
	return out, walkErr
}

func skipDirName(name string) bool {
	return strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules"
}

func skipWalkName(rel string) bool {
	dir := path.Dir(rel)
	if dir == "." {
		return false
	}
	for seg := range strings.SplitSeq(dir, "/") {
		if skipDirName(seg) {
			return true
		}
	}
	return false
}
