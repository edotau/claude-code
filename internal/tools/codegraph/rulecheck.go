package codegraph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const defaultRulesFile = "internal/assets/layers.toml"

// importCacheSuffix names the import-scan cache after its database.
const importCacheSuffix = ".imports"

var defaultRulesCandidates = []string{"layers.toml", "internal/assets/layers.toml"}

// loadRules resolves the rule file: supplied bytes for "-", an explicit path, else default candidates when present.
func loadRules(root, rulesPath string, data []byte) (graph.Rules, bool, error) {
	if rulesPath == "-" || (rulesPath == "" && data != nil) {
		if data == nil {
			return graph.Rules{}, false, errors.New("rules \"-\" needs rule data on standard input")
		}
		rules, err := layers.Decode(data)
		return rules, err == nil, err
	}
	if rulesPath == "" {
		for _, cand := range defaultRulesCandidates {
			p := filepath.Join(root, cand)
			if _, err := os.Stat(p); err == nil {
				rules, err := layers.LoadFile(p)
				return rules, err == nil, err
			}
		}
		return graph.Rules{}, false, nil
	}
	if !filepath.IsAbs(rulesPath) {
		rulesPath = filepath.Join(root, rulesPath)
	}
	rules, err := layers.LoadFile(rulesPath)
	return rules, err == nil, err
}

func (idx *Index) rules(rulesPath string) (graph.Rules, bool, error) {
	return loadRules(idx.root, rulesPath, idx.rulesData)
}

// fileRules is the checkout's own layers.toml; a missing or broken file means no ignore list and no layer names.
func (idx *Index) fileRules() (graph.Rules, bool) {
	idx.rulesOnce.Do(func() {
		rules, ok, err := loadRules(idx.root, "", nil)
		idx.ownRules, idx.hasOwnRules = rules, ok && err == nil
	})
	return idx.ownRules, idx.hasOwnRules
}

// importScan is a rule check's input: imports read straight from source in the host build context, like `go list`.
type importScan struct {
	scan  extract.ImportScan
	notes []string
}

// importCache is the scan cache beside the checkout's database; an index without one has no cache.
func (idx *Index) importCache() extract.ImportCache {
	if idx.dbPath == "" {
		return extract.ImportCache{}
	}
	return extract.ImportCache{Path: idx.dbPath + importCacheSuffix, Version: extractorVersion}
}

func scanImports(ctx context.Context, root string, rules graph.Rules, tests bool, op graph.Op,
	cache extract.ImportCache) (importScan, error) {
	opts := extract.ImportOptions{Tests: tests, SkipQuality: op != graph.OpCheck, NeedSymbols: shapeFilter(rules, op),
		Cache: cache}
	scan, err := extract.ScanImportsWith(ctx, root, rules.Ignore, opts)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return importScan{}, ctxErr
	}
	result := importScan{scan: scan}
	if err != nil {
		result.notes = append(result.notes, fmt.Sprintf("import scan incomplete: %v", err))
	}
	return result, nil
}

// shapeFilter limits symbol extraction to packages potentially covered by declaration rules.
func shapeFilter(rules graph.Rules, op graph.Op) func(string) bool {
	var patterns []string
	for _, layer := range rules.Layers {
		if op != graph.OpStats && len(layer.Declares) > 0 {
			patterns = append(patterns, layer.Dirs...)
		}
	}
	return func(dir string) bool {
		for _, pattern := range patterns {
			if layers.MatchGlob(pattern, dir) {
				return true
			}
		}
		return false
	}
}

// incomplete says why the scan did not cover the whole tree.
func (s importScan) incomplete() string {
	if len(s.notes) > 0 {
		return strings.Join(s.notes, "; ")
	}
	return "import scan incomplete"
}

func (s importScan) checkInput(q graph.Query) layers.CheckInput {
	blank := make([]layers.BlankImport, 0, len(s.scan.BlankImports))
	for _, b := range s.scan.BlankImports {
		blank = append(blank, layers.BlankImport{FromPkg: b.FromPkg, ToPkg: b.ToPkg, File: b.File, Line: b.Line, IsTest: b.IsTest})
	}
	packages := append(append([]graph.Node(nil), s.scan.Packages...), s.scan.ExtPackages...)
	return layers.CheckInput{Module: s.scan.Module, Packages: packages, Imports: s.scan.Imports,
		PkgEdges: s.scan.PkgEdges, Symbols: s.scan.Symbols, BlankImports: blank, Quality: s.scan.Quality,
		Complete: s.scan.Complete, Targets: q.Targets, IncludeTests: q.Tests}
}

func (idx *Index) opCheck(ctx context.Context, q graph.Query, res *graph.Result) error {
	rules, ok, err := idx.rules(q.Rules)
	if err != nil {
		return err
	}
	if !ok {
		return &graph.NoRulesError{Root: idx.root, File: defaultRulesFile}
	}
	scanned, err := scanImports(ctx, idx.root, rules, rules.Tests != graph.TestsExempt || q.Tests, q.Op, idx.importCache())
	if err != nil {
		return err
	}
	in := scanned.checkInput(q)
	report := layers.Check(rules, in)
	res.Check = &report
	res.Snapshot.RulesHash = rules.Hash
	res.Notes = append(append(res.Notes, layers.Warnings(rules, in)...), scanned.notes...)
	return nil
}

func (idx *Index) opView(ctx context.Context, q graph.Query, res *graph.Result) error {
	rules, ok, err := idx.rules(q.Rules)
	if err != nil {
		return err
	}
	level := graph.ViewLevel(q.Level)
	if level == "" && !ok {
		level = graph.ViewPackage
	}
	scanned, err := scanImports(ctx, idx.root, rules, q.Tests, q.Op, idx.importCache())
	if err != nil {
		return err
	}
	var violations []graph.Violation
	if ok {
		whole := q
		whole.Targets = nil
		violations = layers.Check(rules, scanned.checkInput(whole)).Violations
		res.Snapshot.RulesHash = rules.Hash
	}
	packages, files, edges := scopeView(scanned.scan, q.Targets)
	view := layers.BuildView(rules, level, packages, files, edges, violations)
	res.View = &view
	res.PkgEdges = edges
	res.Notes = append(res.Notes, scanned.notes...)
	return nil
}

// opStats adds the per-layer line counts, from the layer view with tests counted, when a rule file exists.
func (idx *Index) opStats(ctx context.Context, q graph.Query, res *graph.Result) error {
	rules, ok, err := idx.rules(q.Rules)
	if err != nil || !ok {
		return err
	}
	scanned, err := scanImports(ctx, idx.root, rules, true, graph.OpStats, idx.importCache())
	if err != nil {
		return err
	}
	scan := scanned.scan
	view := layers.BuildView(rules, graph.ViewLayer, scan.Packages, scan.Files, scan.PkgEdges, nil)
	view.Edges = nil
	res.View = &view
	res.Snapshot.RulesHash = rules.Hash
	res.Notes = append(res.Notes, scanned.notes...)
	return nil
}

// scopeView limits a view to the targeted packages, their files and the edges between them; no targets keeps all.
func scopeView(scan extract.ImportScan, targets []string) ([]graph.Node, []graph.Node, []graph.PkgEdge) {
	if len(targets) == 0 {
		return scan.Packages, scan.Files, scan.PkgEdges
	}
	var packages, files []graph.Node
	for _, pkg := range scan.Packages {
		if layers.MatchesTarget(targets, pkg.Path) {
			packages = append(packages, pkg)
		}
	}
	for _, file := range scan.Files {
		if layers.MatchesTarget(targets, path.Dir(file.Path)) {
			files = append(files, file)
		}
	}
	var edges []graph.PkgEdge
	for _, edge := range scan.PkgEdges {
		if layers.MatchesTarget(targets, edge.From.Value()) && layers.MatchesTarget(targets, edge.To.Value()) {
			edges = append(edges, edge)
		}
	}
	return packages, files, edges
}

// groupOf names a package's bucket for dir- and layer-level cycles; without rules a dir is its first two segments.
func groupOf(rules graph.Rules, hasRules bool, level, dir string) string {
	asg, ok := layers.Assign(rules, dir)
	if level == string(graph.ViewLayer) {
		if hasRules && ok {
			return "layer:" + string(asg.Layer.Name)
		}
		return "layer:unassigned"
	}
	if hasRules && ok {
		return "pkg:" + asg.Unit
	}
	parts := strings.Split(dir, "/")
	return "pkg:" + strings.Join(parts[:min(2, len(parts))], "/")
}
