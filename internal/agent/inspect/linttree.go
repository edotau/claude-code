// `agents lint` tree rows: vet the direct in-module neighbors (imports and importers) of each linted Go package.

package inspect

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/dev/review/diff"
)

// checkTree is the tree row's check name.
const checkTree = "vet (tree)"

// treeReport vets the packages one hop from g's own, so a change that breaks a caller or its test shows up here.
func (g *checkGroup) treeReport(ctx context.Context, cwd string) CheckReport {
	own := g.packages()
	if g.tc.kind != kindGo || len(own) == 0 {
		return CheckReport{}
	}
	graph, err := diff.GoImportGraph(ctx, g.root, diff.GoList{Tests: true, Lenient: true, Env: checkEnv()})
	if err != nil {
		return CheckReport{Checks: []CheckRow{{Path: displayPath(cwd, g.root), Toolchain: g.tc.kind, Check: checkTree,
			Status: CheckSkipped, Reason: err.Error()}}}
	}
	all := gateInput{root: g.root, pkgs: treeNeighbors(own, graph)}
	if len(all.pkgs) == 0 {
		return CheckReport{}
	}
	st := stepFor(gateVet)
	ls, err := g.loadState(ctx, all.pkgs, false)
	if err != nil {
		return CheckReport{Checks: []CheckRow{{Path: displayPath(cwd, g.root), Toolchain: g.tc.kind, Check: checkTree,
			Status: CheckSkipped, Reason: err.Error()}}}
	}
	res, took := GateResult{Name: st.gate}, time.Duration(0)
	if in := (gateInput{root: g.root, pkgs: ls.loaded(all.pkgs)}); len(in.pkgs) > 0 { // a load failure aborts go vet
		res, took = runDef(ctx, gateDef{st.gate, false, stepGate(st), st.parse}, in)
		res.Findings = append(res.Findings, g.unvetted(ctx, in.pkgs, res)...)
	}
	if pre := ls.findings(all.pkgs, st.gate, true); len(pre) > 0 { // every pkg left out of vet has one
		res.Findings = append(res.Findings, pre...)
		res.Status = "FAIL"
	}
	found := g.findings(res.Findings, cwd)
	return CheckReport{Checks: g.rows(checkTree, g.units(st, all, cwd), res, found, took), Findings: found}
}

// treeNeighbors lists own's direct ./dir neighbors with Go files, minus own; graph is a `go list ./...` run.
func treeNeighbors(own []string, graph diff.GoGraph) []string {
	listed := map[string]bool{}
	for _, p := range graph.Packages {
		if graph.Dirs[p.ImportPath] == p.Dir && p.Dir != "" && p.HasFiles() {
			listed[p.Dir] = true
		}
	}
	var out []string
	for _, p := range own {
		dir := path.Clean(strings.TrimPrefix(p, "./"))
		for _, n := range slices.Concat(graph.Imports[dir], graph.Importers[dir]) {
			if rel := "./" + n; listed[n] && !slices.Contains(own, rel) {
				out = append(out, rel)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// unvetted flags each package go vet skipped because a dependency failed to build; a silent package is not a clean one.
func (g *checkGroup) unvetted(ctx context.Context, pkgs []string, res GateResult) []Finding {
	if res.Status == "skip" || len(res.Findings) == 0 {
		return nil
	}
	ls, err := g.loadState(ctx, pkgs, true)
	if err != nil { // vet skipped some pkgs; none of them may read as clean
		out := make([]Finding, len(pkgs))
		for i, p := range pkgs {
			out[i] = Finding{Path: strings.TrimPrefix(p, "./"), Tool: res.Name, Message: "not checked (dependency build check failed: " + err.Error() + ")"}
		}
		return out
	}
	return ls.findings(pkgs, res.Name, false)
}

// loadState is a `go list -e -deps -test` view of some packages, by dir: who failed, and whom a failure blocked.
type loadState struct {
	failed    map[string]*diff.GoPackageError // in-module dir to the first error it holds
	blockedBy map[string]string               // listed dir to the failed dependency dir that stops it
}

// loadState lists pkgs with their dependencies and tests; export adds build errors to the load errors.
func (g *checkGroup) loadState(ctx context.Context, pkgs []string, export bool) (loadState, error) {
	ls := loadState{failed: map[string]*diff.GoPackageError{}, blockedBy: map[string]string{}}
	ctx, cancel := context.WithTimeout(ctx, checkStepTimeout) // an export run builds, so it gets a gate's deadline
	defer cancel()
	graph, err := diff.GoImportGraph(ctx, g.root, diff.GoList{Patterns: pkgs, Tests: true, Lenient: true, Deps: true,
		Export: export, Env: checkEnv()})
	if err != nil {
		return ls, err
	}
	dirOf := recordDirs(graph)
	prodFailed := failures(graph, dirOf, ls.failed)
	for _, p := range graph.Packages {
		if dir, dep := blocker(graph, dirOf, ls.failed, prodFailed, p); dep != "" && (ls.blockedBy[dir] == "" || dep < ls.blockedBy[dir]) {
			ls.blockedBy[dir] = dep
		}
	}
	return ls, nil
}

// failures fills failed by dir and returns the non-test subset; a test-only failure blocks no importer.
func failures(graph diff.GoGraph, dirOf map[string]string, failed map[string]*diff.GoPackageError) map[string]*diff.GoPackageError {
	prod := map[string]*diff.GoPackageError{}
	for _, p := range graph.Packages {
		at, id := errorHolder(dirOf, p)
		if at == "" {
			continue
		}
		if failed[at] == nil {
			failed[at] = p.Error
		}
		if prod[at] == nil && graph.Dirs[id] == at {
			prod[at] = p.Error
		}
	}
	return prod
}

// recordDirs maps each record id, and its bare path, to its in-module dir: "p [q.test]" is p's, an xtest its ForTest's.
func recordDirs(graph diff.GoGraph) map[string]string {
	dirOf := make(map[string]string, len(graph.Packages))
	for _, p := range graph.Packages {
		base, _, _ := strings.Cut(p.ImportPath, " ") // an ImportStack names an xtest by its bare path
		d := graph.Dirs[base]
		if d == "" && strings.HasSuffix(base, "_test") { // an xtest has no dir of its own
			d = graph.Dirs[p.ForTest]
		}
		if d != "" {
			dirOf[p.ImportPath], dirOf[base] = d, cmp.Or(dirOf[base], d)
		}
	}
	return dirOf
}

// blocker is p's dir and its first failed dependency dir, when p itself is fine and go list marked it incomplete.
func blocker(graph diff.GoGraph, dirOf map[string]string, failed, prodFailed map[string]*diff.GoPackageError, p diff.GoPackage) (dir, dep string) {
	dir = dirOf[p.ImportPath]
	if dir == "" || failed[dir] != nil || len(p.DepsErrors) == 0 && !p.Incomplete ||
		p.ForTest != "" && graph.Dirs[p.ForTest] != dir { // a dependency rebuilt for another package's test
		return dir, ""
	}
	for _, d := range p.Deps { // sorted, so the first failed one is the smallest
		if dd := dirOf[d]; dd != dir && prodFailed[dd] != nil {
			return dir, dd
		}
	}
	return dir, ""
}

// errorHolder is the dir and record id holding p's own error: p's, else the nearest in-module importer on its stack.
func errorHolder(dirOf map[string]string, p diff.GoPackage) (dir, id string) {
	if p.Error == nil {
		return "", ""
	}
	if at := dirOf[p.ImportPath]; at != "" {
		return at, p.ImportPath
	}
	for _, id := range slices.Backward(p.Error.ImportStack) { // an outside chain (p -> x -> y) stops at p
		if at := dirOf[id]; at != "" {
			return at, id
		}
	}
	return "", ""
}

// loaded keeps the pkgs that neither failed nor were blocked.
func (ls loadState) loaded(pkgs []string) []string {
	return slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool {
		dir := strings.TrimPrefix(p, "./")
		return ls.failed[dir] != nil || ls.blockedBy[dir] != ""
	})
}

// findings names each blocked pkg and, with failed, each pkg that failed itself with its error.
func (ls loadState) findings(pkgs []string, tool string, failed bool) []Finding {
	var out []Finding
	for _, p := range pkgs {
		dir := strings.TrimPrefix(p, "./")
		if d := ls.blockedBy[dir]; d != "" {
			out = append(out, Finding{Path: dir, Tool: tool, Message: "not run (a dependency failed: " + d + ")"})
		}
		if e := ls.failed[dir]; e != nil && failed {
			msg := strings.TrimSpace(e.Err)
			if e.Pos != "" {
				msg = e.Pos + ": " + msg
			}
			out = append(out, Finding{Path: dir, Tool: tool, Message: msg})
		}
	}
	return out
}
