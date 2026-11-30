// `agents lint` tree rows: vet the direct in-module neighbors (imports and importers) of each linted Go package.

package inspect

import (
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
	ls := g.loadState(ctx, all.pkgs, false)
	res, took := GateResult{Name: st.gate}, time.Duration(0)
	if in := (gateInput{root: g.root, pkgs: ls.loaded(all.pkgs)}); len(in.pkgs) > 0 { // a load failure aborts go vet
		res, took = runDef(ctx, gateDef{st.gate, false, stepGate(st), st.parse}, in)
		res.Findings = append(res.Findings, g.unvetted(ctx, in.pkgs, res)...)
	}
	res.Findings = append(res.Findings, ls.findings(all.pkgs, st.gate, true)...)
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
	return g.loadState(ctx, pkgs, true).findings(pkgs, res.Name, false)
}

// loadState is a `go list -e -deps -test` view of some packages, by dir: who failed, and whom a failure blocked.
type loadState struct {
	failed    map[string]*diff.GoPackageError // in-module dir to the first error it holds
	blockedBy map[string]string               // listed dir to the failed dependency dir that stops it
}

// loadState lists pkgs with their dependencies and tests; export adds build errors to the load errors.
func (g *checkGroup) loadState(ctx context.Context, pkgs []string, export bool) loadState {
	ls := loadState{failed: map[string]*diff.GoPackageError{}, blockedBy: map[string]string{}}
	graph, err := diff.GoImportGraph(ctx, g.root, diff.GoList{Patterns: pkgs, Tests: true, Lenient: true, Deps: true,
		Export: export, Env: checkEnv()})
	if err != nil {
		return ls
	}
	for _, p := range graph.Packages {
		if at := errorHolder(graph, p); at != "" && ls.failed[at] == nil {
			ls.failed[at] = p.Error
		}
	}
	for _, p := range graph.Packages {
		if dir, dep := blocker(graph, ls.failed, p); dep != "" && (ls.blockedBy[dir] == "" || dep < ls.blockedBy[dir]) {
			ls.blockedBy[dir] = dep
		}
	}
	return ls
}

// blocker is p's dir and its first failed dependency dir, when p itself is fine and go list marked it incomplete.
func blocker(graph diff.GoGraph, failed map[string]*diff.GoPackageError, p diff.GoPackage) (dir, dep string) {
	dir = variantDir(graph, p.ImportPath)
	if dir == "" || failed[dir] != nil || len(p.DepsErrors) == 0 && !p.Incomplete ||
		p.ForTest != "" && graph.Dirs[p.ForTest] != dir { // a dependency rebuilt for another package's test
		return dir, ""
	}
	for _, d := range p.Deps { // sorted, so the first failed one is the smallest
		if dd := variantDir(graph, d); dd != dir && failed[dd] != nil {
			return dir, dd
		}
	}
	return dir, ""
}

// errorHolder is the dir of the in-module package p's own error sits in: p itself, else the last importer naming p.
func errorHolder(graph diff.GoGraph, p diff.GoPackage) string {
	if p.Error == nil {
		return ""
	}
	if at := graph.Dirs[p.ImportPath]; at != "" || len(p.Error.ImportStack) == 0 {
		return at
	}
	return variantDir(graph, p.Error.ImportStack[len(p.Error.ImportStack)-1])
}

// variantDir is the dir of a package id; a test variant "p [q.test]" is p's.
func variantDir(graph diff.GoGraph, id string) string {
	p, _, _ := strings.Cut(id, " ")
	return graph.Dirs[p]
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
