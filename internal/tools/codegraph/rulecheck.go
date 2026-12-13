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

func scanImports(ctx context.Context, root string, rules graph.Rules, tests bool) (importScan, error) {
	scan, err := extract.ScanImports(ctx, root, rules.Ignore, tests)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return importScan{}, ctxErr
	}
	result := importScan{scan: scan}
	if err != nil {
		// Files that failed to parse make the scan incomplete; the report says so instead of failing.
		result.notes = append(result.notes, fmt.Sprintf("import scan incomplete: %v", err))
	}
	return result, nil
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
		return fmt.Errorf("%w: add %s at %s or pass rules", graph.ErrNoRules, defaultRulesFile, idx.root)
	}
	scanned, err := scanImports(ctx, idx.root, rules, rules.Tests != graph.TestsExempt || q.Tests)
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
		// Without a rule file every package is unassigned, so the layer view would be one box.
		level = graph.ViewPackage
	}
	scanned, err := scanImports(ctx, idx.root, rules, q.Tests)
	if err != nil {
		return err
	}
	var violations []graph.Violation
	if ok {
		// Violations come from the whole tree so an edge keeps its verdict whatever the view is limited to.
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
	if _, ok, err := idx.rules(q.Rules); err != nil || !ok {
		return err
	}
	vq := q
	vq.Tests, vq.Level, vq.Targets = true, string(graph.ViewLayer), nil
	if err := idx.opView(ctx, vq, res); err != nil {
		return err
	}
	res.PkgEdges = nil
	if res.View != nil {
		res.View.Edges = nil
	}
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
