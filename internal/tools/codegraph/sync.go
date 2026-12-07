package codegraph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/sqlite"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

const maxIndexFiles = 20000

// SyncOptions selects how much of the incremental sync runs.
type SyncOptions struct {
	Full         bool
	SyntaxOnly   bool
	NoHistory    bool
	ReadOnlySync bool
}

// SyncReport says what one sync changed.
type SyncReport struct {
	Snapshot        graph.Snapshot
	ParsedFiles     int
	DeletedFiles    int
	RetypedPackages int
	PrunedDBs       int
	Notes           []string
}

type stamp struct {
	id          int64
	size, mtime int64
	hash        string
}

type syncPlan struct {
	full       bool
	module     string
	gomodHash  string
	listed     []string
	nested     []string
	truncated  bool
	stamps     map[string]stamp
	extractors []extract.Extractor
}

// fileScan is one listed file whose stamp differed; touch means the content hash still matches.
type fileScan struct {
	rel         string
	size, mtime int64
	hash        string
	touch       bool
	gone        bool
	excluded    bool
	facts       extract.FileFacts
	err         error
}

// Sync brings the index up to date with the working tree (section 5, steps 1-8).
func (idx *Index) Sync(ctx context.Context, opts SyncOptions) (SyncReport, error) {
	var report SyncReport
	if err := idx.requireWritable(); err != nil {
		return report, err
	}
	plan, err := idx.planSync(ctx, opts)
	if err != nil {
		return report, err
	}
	scans, err := idx.scanFiles(ctx, plan)
	if err != nil {
		return report, err
	}
	err = sqlite.WithTx(ctx, idx.db, func(tx *sql.Tx) error {
		return idx.applySyntax(ctx, tx, plan, scans, &report)
	})
	if err != nil {
		return report, fmt.Errorf("codegraph sync: %w", err)
	}
	idx.module = plan.module
	if err := idx.typedPass(ctx, opts, &report); err != nil {
		return report, err
	}
	idx.syncHistory(ctx, opts, &report)
	if err := idx.finishSync(ctx, &report); err != nil {
		return report, err
	}
	if idx.repoDir != "" {
		report.PrunedDBs = PruneStaleDBs(idx.repoDir, idx.dbPath)
	}
	return report, nil
}

func (idx *Index) planSync(ctx context.Context, opts SyncOptions) (syncPlan, error) {
	plan := syncPlan{extractors: extract.DefaultExtractors(), gomodHash: extract.GoModHash(idx.root)}
	meta, err := readMeta(ctx, idx.db)
	if err != nil {
		return plan, err
	}
	if plan.module, err = extract.ReadModule(idx.root); err != nil {
		return plan, err
	}
	changed := meta[metaExtractor] != extractorVersion || meta[metaToolchain] != runtime.Version() ||
		meta[metaGoModHash] != plan.gomodHash || meta[metaModule] != plan.module
	// A read-only caller cannot re-type, so it keeps the old identity and leaves the rebuild to a shell sync.
	plan.full = opts.Full || meta[metaExtractor] == "" || (changed && !opts.ReadOnlySync)
	if err := idx.listFiles(ctx, &plan); err != nil {
		return plan, err
	}
	plan.stamps = make(map[string]stamp)
	if plan.full {
		return plan, nil
	}
	return plan, idx.loadStamps(ctx, plan.stamps)
}

// listFiles is step 1; layers.toml ignore globs keep ignored trees out of the index when the file exists.
func (idx *Index) listFiles(ctx context.Context, plan *syncPlan) error {
	var ignore []string
	if rules, ok := idx.fileRules(); ok {
		ignore = rules.Ignore
	}
	listed, truncated, err := extract.ListFiles(ctx, idx.root, ignore, maxIndexFiles)
	if err != nil {
		return fmt.Errorf("list files: %w", err)
	}
	plan.truncated = truncated
	for _, rel := range listed {
		if path.Base(rel) == "go.mod" && rel != "go.mod" {
			plan.nested = append(plan.nested, path.Dir(rel)+"/")
		}
		if plan.extractor(rel) != nil {
			plan.listed = append(plan.listed, rel)
		}
	}
	return nil
}

func (idx *Index) loadStamps(ctx context.Context, stamps map[string]stamp) error {
	return queryRows(ctx, idx.db, "SELECT n.path, n.id, f.size, f.mtime_ns, f.hash FROM files f JOIN nodes n ON n.id = f.node",
		nil, func(rows *sql.Rows) error {
			var rel string
			var s stamp
			if err := rows.Scan(&rel, &s.id, &s.size, &s.mtime, &s.hash); err != nil {
				return err
			}
			stamps[rel] = s
			return nil
		})
}

func (p *syncPlan) extractor(rel string) extract.Extractor {
	for _, e := range p.extractors {
		if e.Supports(rel) {
			return e
		}
	}
	return nil
}

// goExcluded mirrors what `go list` leaves out for the host: build constraints, testdata, _ and . dirs, nested modules.
func (p *syncPlan) goExcluded(rel string, src []byte) bool {
	if !extract.MatchBuildContext(rel, src) {
		return true
	}
	for _, dir := range p.nested {
		if strings.HasPrefix(rel, dir) {
			return true
		}
	}
	for part := range strings.SplitSeq(path.Dir(rel), "/") {
		if part == "testdata" || strings.HasPrefix(part, "_") || (strings.HasPrefix(part, ".") && part != ".") {
			return true
		}
	}
	return false
}

// staleFiles is step 2's cheap half: every listed file whose (size, mtime) stamp differs or that vanished.
func (idx *Index) staleFiles(plan syncPlan) []fileScan {
	var scans []fileScan
	for _, rel := range plan.listed {
		info, err := os.Stat(filepath.Join(idx.root, filepath.FromSlash(rel)))
		if err != nil {
			scans = append(scans, fileScan{rel: rel, gone: true})
			continue
		}
		size, mtime := info.Size(), info.ModTime().UnixNano()
		if old, ok := plan.stamps[rel]; ok && old.size == size && old.mtime == mtime {
			continue
		}
		scans = append(scans, fileScan{rel: rel, size: size, mtime: mtime})
	}
	return scans
}

// scanFiles hashes and extracts every stale file on GOMAXPROCS workers.
func (idx *Index) scanFiles(ctx context.Context, plan syncPlan) ([]fileScan, error) {
	scans := idx.staleFiles(plan)
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range max(1, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for i := range jobs {
				if !scans[i].gone && ctx.Err() == nil {
					idx.scanOne(ctx, plan, &scans[i])
				}
			}
		})
	}
	for i := range scans {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, scan := range scans {
		if scan.err != nil {
			return nil, scan.err
		}
	}
	return scans, nil
}

func (idx *Index) scanOne(ctx context.Context, plan syncPlan, scan *fileScan) {
	src, err := os.ReadFile(filepath.Join(idx.root, filepath.FromSlash(scan.rel)))
	if err != nil {
		scan.gone = true
		return
	}
	scan.hash = fsx.SHA256Bytes(src)
	if old, ok := plan.stamps[scan.rel]; ok && old.hash == scan.hash {
		scan.touch = true
		return
	}
	extractor := plan.extractor(scan.rel)
	facts, err := extractor.Extract(ctx, idx.root, scan.rel, plan.module, src)
	if ctxErr := ctx.Err(); ctxErr != nil {
		scan.err = ctxErr
		return
	}
	if facts.File.ID == "" {
		scan.err = fmt.Errorf("extract %s: %w", scan.rel, errors.Join(err, errors.New("no file facts")))
		return
	}
	// A parse error keeps whatever facts the extractor recovered; the file is marked unparsed.
	facts.Unparsed = facts.Unparsed || err != nil
	scan.facts = facts
	scan.excluded = extractor.Lang() == graph.LangGo && plan.goExcluded(scan.rel, src)
}

// applySyntax is steps 2-3 in one transaction; nodes go in before deletes so a symbol that moved files keeps its row.
func (idx *Index) applySyntax(ctx context.Context, tx *sql.Tx, plan syncPlan, scans []fileScan, report *SyncReport) error {
	if plan.full {
		if _, err := tx.ExecContext(ctx, "DELETE FROM nodes"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE key = ?", metaCochangeHead); err != nil {
			return err
		}
	}
	// Nothing listed is stale and nothing indexed vanished: the index already holds this tree, tidied by its last write.
	if !plan.full && len(scans) == 0 && !plan.vanished() {
		return writeSyncMeta(ctx, tx, idx.root, plan)
	}
	w, err := newWriter(ctx, tx)
	if err != nil {
		return err
	}
	defer w.close()
	changed, err := touchScans(ctx, tx, scans)
	if err != nil {
		return err
	}
	fileIDs, err := w.writeNodes(plan.module, changed)
	if err != nil {
		return err
	}
	if report.DeletedFiles, err = w.deleteUnlisted(plan, scans); err != nil {
		return err
	}
	if err := w.writeEdges(fileIDs, changed); err != nil {
		return err
	}
	report.ParsedFiles = len(changed)
	if err := tidyNodes(ctx, tx, plan.module); err != nil {
		return err
	}
	return writeSyncMeta(ctx, tx, idx.root, plan)
}

// vanished reports a stamped file the listing no longer has: its rows are still to be deleted.
func (p syncPlan) vanished() bool {
	listed := make(map[string]bool, len(p.listed))
	for _, rel := range p.listed {
		listed[rel] = true
	}
	for rel := range p.stamps {
		if !listed[rel] {
			return true
		}
	}
	return false
}

// touchScans refreshes the stamps of files whose content hash still matches and returns the scans to re-parse.
func touchScans(ctx context.Context, tx *sql.Tx, scans []fileScan) ([]*fileScan, error) {
	var changed []*fileScan
	for i := range scans {
		scan := &scans[i]
		if scan.gone {
			continue
		}
		if !scan.touch {
			changed = append(changed, scan)
			continue
		}
		// Key and hash guard against a row a concurrent sync rewrote since the stamps were read.
		_, err := tx.ExecContext(ctx, `UPDATE files SET size = ?, mtime_ns = ?
			WHERE node = (SELECT id FROM nodes WHERE key = ?) AND hash = ?`, scan.size, scan.mtime, "file:"+scan.rel, scan.hash)
		if err != nil {
			return nil, err
		}
	}
	return changed, nil
}

// deleteUnlisted removes vanished files and symbols no file declares any more; it runs after every node upsert.
func (w *writer) deleteUnlisted(plan syncPlan, scans []fileScan) (int, error) {
	keep := make(map[string]bool, len(plan.listed))
	for _, rel := range plan.listed {
		keep[rel] = true
	}
	for _, scan := range scans {
		if scan.gone {
			delete(keep, scan.rel)
		}
	}
	deleted := 0
	for rel, old := range plan.stamps {
		if keep[rel] {
			continue
		}
		if err := w.deleteFile(old.id, graph.NodeID("file:"+rel)); err != nil {
			return deleted, err
		}
		deleted++
	}
	for _, sym := range w.stale {
		result, err := w.tx.ExecContext(w.ctx, "DELETE FROM nodes WHERE key = ? AND file = ?", string(sym.key), sym.file)
		if err != nil {
			return deleted, err
		}
		// No row means the symbol moved to another file in this sync and stays indexed under its old row id.
		if n, _ := result.RowsAffected(); n > 0 {
			delete(w.ids, sym.key)
		}
	}
	return deleted, nil
}

// deleteFile drops one file row and what cascades from it; implements edges it owned force a later recompute.
func (w *writer) deleteFile(id int64, key graph.NodeID) error {
	// An empty shape_hash never equals a computed one, so the typed pass reloads every package for implements.
	_, err := w.tx.ExecContext(w.ctx, `UPDATE packages SET shape_hash = '' WHERE node = (SELECT pkg FROM nodes WHERE id = ?1)
		AND EXISTS (SELECT 1 FROM edges WHERE owner = ?1 AND kind = 'implements')`, id)
	if err != nil {
		return err
	}
	symbols, err := w.symbolKeys(id)
	if err != nil {
		return err
	}
	// The key guards against a row id reused by a concurrent sync since the stamps were read.
	result, err := w.tx.ExecContext(w.ctx, "DELETE FROM nodes WHERE id = ? AND key = ?", id, string(key))
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil
	}
	delete(w.ids, key)
	for sym := range symbols {
		delete(w.ids, sym)
	}
	return nil
}

// tidyNodes keeps derived rows deterministic: package stamps, module containment, and no orphan packages.
func tidyNodes(ctx context.Context, tx *sql.Tx, module string) error {
	statements := []string{
		// Importers of a package about to vanish are re-typed: an empty src_hash never matches a real one.
		`UPDATE packages SET src_hash = '' WHERE node IN (
		   SELECT f.pkg FROM edges e JOIN nodes f ON f.id = e.src JOIN nodes d ON d.id = e.dst
		   WHERE e.kind = 'imports' AND d.kind = 'package' AND d.origin = 'local' AND f.pkg <> d.id
		     AND NOT EXISTS (SELECT 1 FROM nodes x WHERE x.pkg = d.id AND x.kind = 'file'))`,
		`DELETE FROM nodes WHERE kind = 'package' AND origin = 'local'
		   AND NOT EXISTS (SELECT 1 FROM nodes f WHERE f.pkg = nodes.id AND f.kind = 'file')`,
		`DELETE FROM nodes WHERE kind = 'package' AND origin <> 'local'
		   AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.dst = nodes.id)`,
		`INSERT INTO packages(node, src_hash, api_hash, typed)
		   SELECT id, '', '', 0 FROM nodes WHERE kind = 'package' AND origin = 'local'
		   AND id NOT IN (SELECT node FROM packages)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if module == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO edges(src, dst, kind, tier)
		SELECT m.id, p.id, 'declares', 'extracted' FROM nodes m, nodes p
		WHERE m.key = ? AND p.kind = 'package' AND p.origin = 'local'
		  AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.src = m.id AND e.dst = p.id AND e.kind = 'declares')`,
		"mod:"+module)
	return err
}

func writeSyncMeta(ctx context.Context, tx *sql.Tx, root string, plan syncPlan) error {
	values := map[string]string{metaRoot: root, metaTruncated: strconv.Itoa(boolInt(plan.truncated))}
	if plan.full {
		values[metaExtractor] = extractorVersion
		values[metaToolchain] = runtime.Version()
		values[metaGoModHash] = plan.gomodHash
		values[metaModule] = plan.module
	}
	return writeMeta(ctx, tx, values)
}

func (idx *Index) finishSync(ctx context.Context, report *SyncReport) error {
	dropped, err := idx.droppedCalls(ctx)
	if err != nil {
		return err
	}
	err = writeMeta(ctx, idx.db, map[string]string{
		metaSyncedAt:     time.Now().UTC().Format(time.RFC3339Nano),
		metaDroppedCalls: strconv.Itoa(dropped),
	})
	if err != nil {
		return err
	}
	report.Snapshot, err = idx.snapshot(ctx)
	return err
}

// droppedCalls counts typed drops of typed packages plus syntax drops of syntax-tier files; excluded files never count.
func (idx *Index) droppedCalls(ctx context.Context) (int, error) {
	var total int
	err := idx.db.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT SUM(dropped) FROM packages WHERE typed = 1), 0) +
		COALESCE((SELECT SUM(dropped) FROM files WHERE state IN ('extracted', 'unparsed')), 0)`).Scan(&total)
	return total, err
}

type nodeRef struct {
	id   int64
	file int64
}

// staleSymbol is a symbol its old file no longer declares; it is deleted unless another file took it over.
type staleSymbol struct {
	key  graph.NodeID
	file int64
}

// writer resolves NodeIDs to row ids inside one transaction; every delete must also drop its keys from ids.
type writer struct {
	ctx   context.Context
	tx    *sql.Tx
	ids   map[graph.NodeID]nodeRef
	stale []staleSymbol
	node  *sql.Stmt
	edge  *sql.Stmt
}

const upsertNodeSQL = `INSERT INTO nodes(key, kind, name, lang, pkg, file, origin, path, sym_kind, recv,
	exported, line, end_line, sig, is_test) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(key) DO UPDATE SET kind = excluded.kind, name = excluded.name, lang = excluded.lang,
	pkg = excluded.pkg, file = excluded.file, origin = excluded.origin, path = excluded.path,
	sym_kind = excluded.sym_kind, recv = excluded.recv, exported = excluded.exported, line = excluded.line,
	end_line = excluded.end_line, sig = excluded.sig, is_test = excluded.is_test RETURNING id`

const insertEdgeSQL = `INSERT INTO edges(src, dst, kind, tier, owner, line, count, via, is_test)
	VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`

func newWriter(ctx context.Context, tx *sql.Tx) (*writer, error) {
	w := &writer{ctx: ctx, tx: tx, ids: make(map[graph.NodeID]nodeRef)}
	err := queryRows(ctx, tx, "SELECT key, id, COALESCE(file, 0) FROM nodes", nil, func(rows *sql.Rows) error {
		var key string
		var ref nodeRef
		if err := rows.Scan(&key, &ref.id, &ref.file); err != nil {
			return err
		}
		w.ids[graph.NodeID(key)] = ref
		return nil
	})
	if err != nil {
		return nil, err
	}
	if w.node, err = tx.PrepareContext(ctx, upsertNodeSQL); err != nil {
		return nil, err
	}
	if w.edge, err = tx.PrepareContext(ctx, insertEdgeSQL); err != nil {
		_ = w.node.Close()
		return nil, err
	}
	return w, nil
}

func (w *writer) close() {
	_ = w.node.Close()
	_ = w.edge.Close()
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// upsert keeps a node's row id stable across re-parses so edges from unchanged files stay attached.
func (w *writer) upsert(n graph.Node, pkg, file int64) (int64, error) {
	nodePath := n.Path
	if n.Kind == graph.NodeModule {
		nodePath = n.Name
	}
	var id int64
	err := w.node.QueryRowContext(w.ctx, string(n.ID), string(n.Kind), n.Name, string(n.Lang), nullID(pkg),
		nullID(file), string(n.Origin), nodePath, string(n.SymKind), n.Recv, boolInt(n.Exported), n.Line,
		n.EndLine, n.Sig, boolInt(n.IsTest)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("write node %s: %w", n.ID, err)
	}
	w.ids[n.ID] = nodeRef{id: id, file: file}
	return id, nil
}

// insertEdge reports false for an edge whose endpoint is not indexed; such an edge is dropped, never guessed.
func (w *writer) insertEdge(e graph.Edge, owner int64) (bool, error) {
	src, okSrc := w.ids[e.From]
	dst, okDst := w.ids[e.To]
	if !okSrc || !okDst {
		return false, nil
	}
	_, err := w.edge.ExecContext(w.ctx, src.id, dst.id, string(e.Kind), string(e.Tier), nullID(owner), e.Line,
		max(1, e.Count), e.Via, boolInt(e.IsTest))
	if err != nil {
		return false, fmt.Errorf("write edge %s -> %s: %w", e.From, e.To, err)
	}
	return true, nil
}

func (w *writer) ensure(n graph.Node) error {
	if _, ok := w.ids[n.ID]; ok {
		return nil
	}
	_, err := w.upsert(n, 0, 0)
	return err
}

// writeNodes writes every changed file's nodes before any edge, so cross-file and Markdown targets resolve.
func (w *writer) writeNodes(module string, scans []*fileScan) ([]int64, error) {
	if module != "" && len(scans) > 0 {
		mod := graph.Node{ID: graph.NodeID("mod:" + module), Kind: graph.NodeModule, Name: module}
		if err := w.ensure(mod); err != nil {
			return nil, err
		}
	}
	if err := w.writePackages(scans); err != nil {
		return nil, err
	}
	fileIDs := make([]int64, len(scans))
	for i, scan := range scans {
		id, err := w.writeFileNodes(scan)
		if err != nil {
			return nil, err
		}
		fileIDs[i] = id
		if scan.facts.File.Lang != graph.LangGo {
			continue
		}
		// A re-parsed Go file is back at the syntax tier, so its package is untyped and stale until the typed pass runs.
		_, err = w.tx.ExecContext(w.ctx, "UPDATE packages SET typed = 0, src_hash = '' WHERE node = ?",
			w.ids[scan.facts.File.Pkg].id)
		if err != nil {
			return nil, err
		}
	}
	return fileIDs, nil
}

func (w *writer) writeEdges(fileIDs []int64, scans []*fileScan) error {
	for i, scan := range scans {
		edges := scan.facts.Edges
		if scan.excluded {
			edges = w.ownEdges(fileIDs[i], edges)
		}
		if err := w.replaceEdges(fileIDs[i], edges, syntaxEdgeKinds); err != nil {
			return err
		}
	}
	return nil
}

// ownEdges drops edges that speak for a symbol another file declares: a host-excluded twin has no say over it.
func (w *writer) ownEdges(fileID int64, edges []graph.Edge) []graph.Edge {
	foreign := func(id graph.NodeID) bool {
		ref := w.ids[id]
		return ref.file != 0 && ref.file != fileID
	}
	return slices.DeleteFunc(slices.Clone(edges), func(e graph.Edge) bool {
		return foreign(e.From) || (e.Kind == graph.EdgeDeclares && foreign(e.To))
	})
}

// packageRank prefers a buildable non-test Go file as the source of a directory's package name and language.
func packageRank(scan *fileScan) int {
	switch {
	case scan.facts.File.Lang != graph.LangGo:
		return 0
	case scan.excluded || scan.facts.Unparsed:
		return 1
	case scan.facts.File.IsTest:
		return 2
	}
	return 3
}

func (w *writer) writePackages(scans []*fileScan) error {
	best := make(map[graph.NodeID]*fileScan)
	for _, scan := range scans {
		if scan.facts.Pkg == nil {
			continue
		}
		id := scan.facts.Pkg.ID
		if cur := best[id]; cur == nil || packageRank(scan) > packageRank(cur) {
			best[id] = scan
		}
		for _, ext := range scan.facts.ExtPackages {
			if err := w.ensure(ext); err != nil {
				return err
			}
		}
	}
	for id, scan := range best {
		// A Markdown or excluded file never renames a package that a buildable Go file already named.
		if _, exists := w.ids[id]; exists && packageRank(scan) < 2 {
			continue
		}
		if _, err := w.upsert(*scan.facts.Pkg, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func fileState(scan *fileScan) string {
	switch {
	case scan.excluded:
		return stateExcluded
	case scan.facts.Unparsed:
		return stateUnparsed
	}
	return stateExtracted
}

func (w *writer) writeFileNodes(scan *fileScan) (int64, error) {
	facts := scan.facts
	fileID, err := w.upsert(facts.File, w.ids[facts.File.Pkg].id, 0)
	if err != nil {
		return 0, err
	}
	stale, err := w.symbolKeys(fileID)
	if err != nil {
		return 0, err
	}
	for _, sym := range facts.Symbols {
		delete(stale, sym.ID)
		// A host-excluded twin (foo_linux.go beside foo_darwin.go) must not take over the buildable declaration.
		if cur, ok := w.ids[sym.ID]; ok && cur.file != fileID && scan.excluded {
			continue
		}
		if _, err := w.upsert(sym, w.ids[sym.Pkg].id, fileID); err != nil {
			return 0, err
		}
	}
	for key := range stale {
		w.stale = append(w.stale, staleSymbol{key: key, file: fileID})
	}
	_, err = w.tx.ExecContext(w.ctx, `INSERT OR REPLACE INTO files(node, size, mtime_ns, hash, lines, generated, state, dropped)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, fileID, scan.size, scan.mtime, scan.hash, facts.File.Lines,
		boolInt(facts.File.Generated), fileState(scan), facts.DroppedCalls)
	return fileID, err
}

func (w *writer) symbolKeys(fileID int64) (map[graph.NodeID]bool, error) {
	keys := make(map[graph.NodeID]bool)
	err := queryRows(w.ctx, w.tx, "SELECT key FROM nodes WHERE file = ? AND kind = 'symbol'", []any{fileID},
		func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			keys[graph.NodeID(key)] = true
			return nil
		})
	return keys, err
}

const (
	syntaxEdgeKinds = "'declares','imports','calls','references'"
	typedEdgeKinds  = "'calls','references'"
)

// replaceEdges swaps the edges a file's text is evidence for; kinds is a fixed SQL list, never caller input.
func (w *writer) replaceEdges(fileID int64, edges []graph.Edge, kinds string) error {
	_, err := w.tx.ExecContext(w.ctx, "DELETE FROM edges WHERE owner = ? AND kind IN ("+kinds+")", fileID)
	if err != nil {
		return err
	}
	for _, edge := range edges {
		if _, err := w.insertEdge(edge, fileID); err != nil {
			return err
		}
	}
	return nil
}
