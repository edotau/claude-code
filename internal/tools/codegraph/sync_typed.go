package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/sqlite"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

// maxTypedRounds bounds the api_hash fixed point; an importer's own API rarely changes when a dependency's does.
const maxTypedRounds = 16

type pkgStamp struct {
	id              int64
	src, api, shape string
}

// typedLoad gathers every loaded package before anything is written, so one transaction holds the whole typed pass.
type typedLoad struct {
	packages   map[string]extract.TypedPackage
	attempted  map[string]bool
	implements []graph.Edge
	all        bool
	context    string
	// syntax holds re-extracted facts of files the checker rejected, keyed by path.
	syntax map[string]extract.FileFacts
}

// typedPass is steps 4-6: re-type packages whose sources changed, then importers of any package whose API changed.
func (idx *Index) typedPass(ctx context.Context, opts SyncOptions, report *SyncReport) error {
	current, stored, err := idx.packageState(ctx)
	if err != nil {
		return err
	}
	dirty := dirtyPackages(current, stored)
	if len(dirty) == 0 {
		return nil
	}
	if reason := idx.typedSkip(opts); reason != "" {
		report.Notes = append(report.Notes, fmt.Sprintf("typed pass skipped (%s): %d packages stale", reason, len(dirty)))
		return nil
	}
	load, err := idx.loadDirty(ctx, current, stored, dirty)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		report.Notes = append(report.Notes, fmt.Sprintf("typed pass failed, syntax tier kept: %v", err))
		return nil
	}
	load.syntax = idx.fallbackFacts(ctx, load)
	err = sqlite.WithTx(ctx, idx.db, func(tx *sql.Tx) error { return writeTyped(ctx, tx, load, current) })
	if err != nil {
		return fmt.Errorf("codegraph typed pass: %w", err)
	}
	report.RetypedPackages = len(load.packages)
	report.Notes = append(report.Notes, typeErrorNotes(load)...)
	return nil
}

const maxTypeErrorNotes = 10

// typeErrorNotes names the first checker error of each package that fell back, so a stale tier has a visible cause.
func typeErrorNotes(load typedLoad) []string {
	var notes []string
	failed := 0
	for _, dir := range slices.Sorted(maps.Keys(load.packages)) {
		pkg := load.packages[dir]
		if pkg.TypeErrors == 0 {
			continue
		}
		if failed++; failed <= maxTypeErrorNotes {
			notes = append(notes, fmt.Sprintf("type errors in %s (%d): %s", dir, pkg.TypeErrors, pkg.FirstError))
		}
	}
	if failed > maxTypeErrorNotes {
		notes = append(notes, fmt.Sprintf("type errors in %d more packages", failed-maxTypeErrorNotes))
	}
	return notes
}

// fallbackFacts re-extracts every file the checker rejected; a file that cannot be read keeps empty facts.
func (idx *Index) fallbackFacts(ctx context.Context, load typedLoad) map[string]extract.FileFacts {
	plan := syncPlan{extractors: extract.DefaultExtractors()}
	facts := make(map[string]extract.FileFacts)
	for _, pkg := range load.packages {
		for _, rel := range pkg.FallbackFiles {
			extractor := plan.extractor(rel)
			src, err := os.ReadFile(filepath.Join(idx.root, filepath.FromSlash(rel)))
			if err != nil || extractor == nil {
				continue
			}
			// A parse error still returns the facts the extractor recovered; the file is then marked unparsed.
			found, err := extractor.Extract(ctx, idx.root, rel, idx.module, src)
			found.Unparsed = found.Unparsed || err != nil
			facts[rel] = found
		}
	}
	return facts
}

func (idx *Index) typedSkip(opts SyncOptions) string {
	switch {
	case opts.SyntaxOnly:
		return "syntax only"
	case opts.ReadOnlySync:
		return "read-only sync"
	case idx.module == "":
		return "no go.mod"
	}
	if _, err := exec.LookPath("go"); err != nil {
		return "go toolchain not on PATH"
	}
	return ""
}

// packageState returns each Go package's hash over its buildable files and the stamps of the last typed attempt.
func (idx *Index) packageState(ctx context.Context) (map[string]string, map[string]pkgStamp, error) {
	parts := make(map[string][]string)
	err := queryRows(ctx, idx.db, `SELECT p.path, f.path, fl.hash FROM nodes f
		JOIN files fl ON fl.node = f.id JOIN nodes p ON p.id = f.pkg
		WHERE f.kind = 'file' AND f.lang = 'go' AND fl.state <> 'excluded' ORDER BY p.path, f.path`, nil,
		func(rows *sql.Rows) error {
			var dir, file, hash string
			if err := rows.Scan(&dir, &file, &hash); err != nil {
				return err
			}
			parts[dir] = append(parts[dir], file+" "+hash)
			return nil
		})
	if err != nil {
		return nil, nil, err
	}
	current := make(map[string]string, len(parts))
	for dir, lines := range parts {
		current[dir] = fsx.SHA256Bytes([]byte(strings.Join(lines, "\n")))
	}
	stored := make(map[string]pkgStamp)
	err = queryRows(ctx, idx.db, `SELECT n.path, n.id, p.src_hash, p.api_hash, p.shape_hash
		FROM packages p JOIN nodes n ON n.id = p.node`, nil, func(rows *sql.Rows) error {
		var dir string
		var s pkgStamp
		if err := rows.Scan(&dir, &s.id, &s.src, &s.api, &s.shape); err != nil {
			return err
		}
		stored[dir] = s
		return nil
	})
	return current, stored, err
}

func dirtyPackages(current map[string]string, stored map[string]pkgStamp) []string {
	var dirty []string
	for dir, hash := range current {
		if stored[dir].src != hash {
			dirty = append(dirty, dir)
		}
	}
	slices.Sort(dirty)
	return dirty
}

// importers maps a local package directory to the Go package directories that import it.
func (idx *Index) importers(ctx context.Context) (map[string][]string, error) {
	result := make(map[string][]string)
	err := queryRows(ctx, idx.db, `SELECT DISTINCT d.path, sp.path FROM edges e
		JOIN nodes f ON f.id = e.src JOIN nodes sp ON sp.id = f.pkg JOIN nodes d ON d.id = e.dst
		WHERE e.kind = 'imports' AND d.origin = 'local' AND f.lang = 'go'`, nil, func(rows *sql.Rows) error {
		var to, from string
		if err := rows.Scan(&to, &from); err != nil {
			return err
		}
		result[to] = append(result[to], from)
		return nil
	})
	return result, err
}

func loadPatterns(dirs []string) []string {
	patterns := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir == "." {
			patterns = append(patterns, ".")
		} else {
			patterns = append(patterns, "./"+dir)
		}
	}
	return patterns
}

// loadDirty widens to every package when a type, interface or method changed: implements can then change anywhere.
func (idx *Index) loadDirty(ctx context.Context, current map[string]string, stored map[string]pkgStamp,
	dirty []string) (typedLoad, error) {
	load := typedLoad{packages: make(map[string]extract.TypedPackage), attempted: make(map[string]bool)}
	importers, err := idx.importers(ctx)
	if err != nil {
		return load, err
	}
	everything := slices.Sorted(maps.Keys(current))
	pending := dirty
	load.all = len(dirty) == len(current)
	for round := 0; len(pending) > 0 && round < maxTypedRounds; round++ {
		batch, err := extract.LoadTyped(ctx, idx.root, idx.module, loadPatterns(pending), true)
		if err != nil {
			return load, err
		}
		load.context = batch.Context
		for _, dir := range pending {
			load.attempted[dir] = true
		}
		next, shapeChanged := load.absorb(batch, current, stored, importers)
		if load.all {
			load.implements = batch.Implements
			break
		}
		pending = next
		if shapeChanged {
			load.all, pending = true, everything
		}
	}
	return load, nil
}

// absorb records a batch and returns the unloaded importers of packages whose exported API hash moved.
func (l *typedLoad) absorb(batch extract.TypedBatch, current map[string]string, stored map[string]pkgStamp,
	importers map[string][]string) ([]string, bool) {
	var next []string
	shapeChanged := false
	for _, pkg := range batch.Packages {
		if _, local := current[pkg.Dir]; !local {
			continue
		}
		l.packages[pkg.Dir] = pkg
		old := stored[pkg.Dir]
		shapeChanged = shapeChanged || old.shape != shapeHash(pkg)
		if old.api == pkg.APIHash {
			continue
		}
		for _, importer := range importers[pkg.Dir] {
			if _, known := current[importer]; known && !l.attempted[importer] {
				next = append(next, importer)
			}
		}
	}
	slices.Sort(next)
	return slices.Compact(next), shapeChanged
}

// shapeHash covers what method sets depend on; unexported names count because they can satisfy local interfaces.
func shapeHash(pkg extract.TypedPackage) string {
	var lines []string
	for _, sym := range pkg.Symbols {
		switch sym.SymKind {
		case graph.SymType, graph.SymInterface, graph.SymMethod:
			lines = append(lines, string(sym.ID)+" "+string(sym.SymKind)+" "+sym.Sig)
		}
	}
	slices.Sort(lines)
	return fsx.SHA256Bytes([]byte(strings.Join(lines, "\n")))
}

func writeTyped(ctx context.Context, tx *sql.Tx, load typedLoad, current map[string]string) error {
	w, err := newWriter(ctx, tx)
	if err != nil {
		return err
	}
	defer w.close()
	for _, dir := range slices.Sorted(maps.Keys(load.attempted)) {
		pkgRef, ok := w.ids[graph.NodeID("pkg:"+dir)]
		if !ok {
			continue
		}
		pkg, loaded := load.packages[dir]
		if !loaded {
			// The loader returned nothing for this directory; stamp the attempt so it is not retried every sync.
			_, err = tx.ExecContext(ctx, "UPDATE packages SET src_hash = ?, typed = 0 WHERE node = ?", current[dir], pkgRef.id)
		} else {
			err = w.writeTypedPackage(pkgRef.id, pkg, current[dir], load.syntax)
		}
		if err != nil {
			return err
		}
	}
	if load.all {
		if err := w.replaceImplements(load.implements); err != nil {
			return err
		}
	}
	if err := rebuildFanout(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE kind = 'package' AND origin <> 'local'
		AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.dst = nodes.id)`); err != nil {
		return err
	}
	return writeMeta(ctx, tx, map[string]string{metaContext: load.context})
}

type typedFile struct {
	id    int64
	path  string
	state string
}

// writeTypedPackage swaps syntax-tier calls and references for exact ones in every file the checker accepted.
func (w *writer) writeTypedPackage(pkgID int64, pkg extract.TypedPackage, srcHash string,
	syntax map[string]extract.FileFacts) error {
	for _, ext := range pkg.ExtPackages {
		if err := w.ensure(ext); err != nil {
			return err
		}
	}
	for _, sym := range pkg.Symbols {
		if sym.Sig == "" {
			continue
		}
		if _, err := w.tx.ExecContext(w.ctx, "UPDATE nodes SET sig = ? WHERE key = ?", sym.Sig, string(sym.ID)); err != nil {
			return err
		}
	}
	if err := w.writeTypedFiles(pkgID, pkg, syntax); err != nil {
		return err
	}
	_, err := w.tx.ExecContext(w.ctx, `UPDATE packages SET src_hash = ?, api_hash = ?, typed = 1, type_errors = ?,
		dropped = ?, shape_hash = ? WHERE node = ?`, srcHash, pkg.APIHash, pkg.TypeErrors, pkg.DroppedCalls,
		shapeHash(pkg), pkgID)
	return err
}

func (w *writer) writeTypedFiles(pkgID int64, pkg extract.TypedPackage, syntax map[string]extract.FileFacts) error {
	files, err := w.goFiles(pkgID)
	if err != nil {
		return err
	}
	byFile := make(map[string][]graph.Edge)
	for _, edge := range pkg.Edges {
		byFile[edge.File] = append(byFile[edge.File], edge)
	}
	for _, file := range files {
		if file.state == stateExcluded {
			continue
		}
		if slices.Contains(pkg.FallbackFiles, file.path) {
			err = w.writeFallbackFile(file, syntax[file.path])
		} else {
			err = w.writeTypedFile(file, byFile[file.path])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) goFiles(pkgID int64) ([]typedFile, error) {
	var files []typedFile
	err := queryRows(w.ctx, w.tx, `SELECT f.id, f.path, fl.state FROM nodes f JOIN files fl ON fl.node = f.id
		WHERE f.pkg = ? AND f.kind = 'file' AND f.lang = 'go' ORDER BY f.path`, []any{pkgID},
		func(rows *sql.Rows) error {
			var file typedFile
			if err := rows.Scan(&file.id, &file.path, &file.state); err != nil {
				return err
			}
			files = append(files, file)
			return nil
		})
	return files, err
}

func (w *writer) writeTypedFile(file typedFile, edges []graph.Edge) error {
	if err := w.replaceEdges(file.id, edges, typedEdgeKinds); err != nil {
		return err
	}
	_, err := w.tx.ExecContext(w.ctx, "UPDATE files SET state = ? WHERE node = ?", stateExact, file.id)
	return err
}

// writeFallbackFile returns a once-typed file to the syntax tier: exact edges and signatures must not outlive it.
func (w *writer) writeFallbackFile(file typedFile, facts extract.FileFacts) error {
	if file.state != stateExact {
		return nil
	}
	var edges []graph.Edge
	for _, edge := range facts.Edges {
		if edge.Kind == graph.EdgeCalls || edge.Kind == graph.EdgeReferences {
			edges = append(edges, edge)
		}
	}
	if err := w.replaceEdges(file.id, edges, typedEdgeKinds); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, "UPDATE nodes SET sig = '' WHERE file = ? AND kind = 'symbol'", file.id); err != nil {
		return err
	}
	state := stateExtracted
	if facts.Unparsed || facts.File.ID == "" {
		state = stateUnparsed
	}
	_, err := w.tx.ExecContext(w.ctx, "UPDATE files SET state = ?, dropped = ? WHERE node = ?", state, facts.DroppedCalls, file.id)
	return err
}

func (w *writer) replaceImplements(edges []graph.Edge) error {
	if _, err := w.tx.ExecContext(w.ctx, "DELETE FROM edges WHERE kind = 'implements'"); err != nil {
		return err
	}
	for _, edge := range edges {
		owner := w.ids[graph.NodeID("file:"+edge.File)].id
		if _, err := w.insertEdge(edge, owner); err != nil {
			return err
		}
	}
	return nil
}

// rebuildFanout derives inferred calls from stored rows so full and incremental syncs agree; via = interface method.
func rebuildFanout(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM edges WHERE kind = 'calls' AND tier = 'inferred'"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO edges(src, dst, kind, tier, owner, line, count, via, is_test)
		SELECT e.src, m.id, 'calls', 'inferred', e.owner, e.line, e.count, im.key, MAX(e.is_test, t.is_test)
		FROM edges e
		JOIN nodes im ON im.id = e.dst AND im.kind = 'symbol' AND im.sym_kind = 'method'
		JOIN nodes i ON i.pkg = im.pkg AND i.kind = 'symbol' AND i.name = im.recv AND i.sym_kind = 'interface'
		JOIN edges imp ON imp.dst = i.id AND imp.kind = 'implements'
		JOIN nodes t ON t.id = imp.src
		JOIN nodes m ON m.pkg = t.pkg AND m.kind = 'symbol' AND m.sym_kind = 'method'
			AND m.recv = t.name AND m.name = im.name
		WHERE e.kind = 'calls' AND e.tier = 'exact'`)
	return err
}
