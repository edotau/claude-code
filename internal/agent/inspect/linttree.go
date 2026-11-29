// `agents lint` tree rows: vet the direct in-module neighbors (imports and importers) of each linted Go package.

package inspect

import (
	"context"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"

	"github.com/edotau/claude-code/internal/dev/review/diff"
)

// checkTree is the tree row's check name.
const checkTree = "vet (tree)"

// treeReport vets the packages one hop from g's own, so a change that breaks a caller or its test shows up here.
func (g *checkGroup) treeReport(ctx context.Context, cwd string) CheckReport {
	ctx = withStepEnv(ctx, checkEnv()) // discovery stays offline like every other Go gate
	own := g.packages()
	if g.tc.kind != kindGo || len(own) == 0 {
		return CheckReport{}
	}
	imports, importers, err := diff.GoImportGraph(ctx, g.root, true, true, checkEnv())
	if err != nil {
		return CheckReport{Checks: []CheckRow{{Path: displayPath(cwd, g.root), Toolchain: g.tc.kind, Check: checkTree,
			Status: CheckSkipped, Reason: err.Error()}}}
	}
	in := gateInput{root: g.root, pkgs: g.buildable(ctx, treeNeighbors(g.root, own, imports, importers))}
	if len(in.pkgs) == 0 {
		return CheckReport{}
	}
	st := stepFor(gateVet)
	res, took := runDef(ctx, gateDef{st.gate, false, stepGate(st), st.parse}, in)
	res.Findings = append(res.Findings, g.unvetted(ctx, in.pkgs, res)...)
	found := g.findings(res.Findings, cwd)
	return CheckReport{Checks: g.rows(checkTree, g.units(st, in, cwd), res, found, took), Findings: found}
}

// treeNeighbors lists own's direct ./dir neighbors, minus own, testdata and dirless imports (they abort go vet).
func treeNeighbors(root string, own []string, imports, importers map[string][]string) []string {
	var out []string
	for _, p := range own {
		dir := path.Clean(strings.TrimPrefix(p, "./"))
		for _, n := range append(slices.Clone(imports[dir]), importers[dir]...) {
			rel := "./" + n
			if !slices.Contains(own, rel) && !slices.Contains(strings.Split(n, "/"), "testdata") &&
				paths.IsDir(filepath.Join(root, n)) {
				out = append(out, rel)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// buildable keeps the pkgs with Go files (tests included) under the active build configuration; others abort go vet.
func (g *checkGroup) buildable(ctx context.Context, pkgs []string) []string {
	if len(pkgs) == 0 {
		return nil
	}
	format := "{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}"
	out, _ := gateRun(ctx, g.root, "go", append([]string{"list", "-e", "-f", format}, pkgs...)...)
	root, err := filepath.EvalSymlinks(g.root)
	if err != nil {
		root = g.root
	}
	has := map[string]bool{}
	for dir := range strings.SplitSeq(out, "\n") {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		rel, _ := filepath.Rel(root, dir)
		if strings.HasPrefix(rel, "..") {
			rel, _ = filepath.Rel(g.root, dir)
		}
		has["./"+filepath.ToSlash(rel)] = true
	}
	return slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool { return !has[p] })
}

// unvetted flags each package go vet skipped because a dependency failed to build; a silent package is not a clean one.
func (g *checkGroup) unvetted(ctx context.Context, pkgs []string, res GateResult) []Finding {
	if res.Status == "skip" || len(res.Findings) == 0 {
		return nil
	}
	ctx = withStepEnv(ctx, checkEnv())
	graph := g.depDirs(ctx, pkgs)
	broken := g.buildFailures(ctx, pkgs, graph.dirOf)
	maps.Copy(broken, graph.loadFailed)
	dirDeps := graph.deps
	var out []Finding
	for _, p := range pkgs {
		dir := strings.TrimPrefix(p, "./")
		if i := slices.IndexFunc(dirDeps[dir], func(d string) bool { return broken[d] }); i >= 0 && !broken[dir] {
			out = append(out, Finding{Path: dir, Tool: res.Name, Message: "not run (a dependency failed: " + dirDeps[dir][i] + ")"})
		}
	}
	return out
}

// reVetHeader reads `# pkg`, `# [pkg]` or `# pkg [pkg.test]`; a bracket either way marks a test variant.
var reVetHeader = regexp.MustCompile(`^# (\[)?(\S+?)\]?( \[\S+\])?$`)

// vetHeader is a `# pkg` line's production package, "" for a test-variant header; header is false for other lines.
func vetHeader(l string) (pkg string, header bool) {
	m := reVetHeader.FindStringSubmatch(strings.TrimRight(l, "\r\n"))
	if m == nil {
		return "", false
	}
	if m[1] != "" || m[3] != "" {
		return "", true
	}
	return m[2], true
}

// gcLine reports a compiler error line: not blank, not a vet: line and not part of a JSON object.
func gcLine(l string) bool {
	return l != "\n" && l != "" && !strings.HasPrefix(l, "vet:") && !strings.ContainsAny(l[:1], "{}\t \"")
}

// buildFailures returns dirs whose package failed gc: a plain line under `# pkg` in `go vet -json` output.
func (g *checkGroup) buildFailures(ctx context.Context, pkgs []string, dirOf map[string]string) map[string]bool {
	out, _ := gateRun(ctx, g.root, "go", append([]string{"vet", "-json"}, pkgs...)...)
	broken, cur := map[string]bool{}, ""
	for l := range strings.Lines(out) {
		if pkg, header := vetHeader(l); header {
			cur = pkg
		} else if cur != "" && gcLine(l) && dirOf[cur] != "" {
			broken[dirOf[cur]] = true
		}
	}
	return broken
}

// depGraph is the `go list -e -test -deps` view: import path to dir, dir to dependency dirs, dirs that failed to load.
type depGraph struct {
	dirOf      map[string]string
	deps       map[string][]string
	loadFailed map[string]bool
}

// depDirs lists pkgs with their dependencies, tests included; project-relative dirs, in-module only.
func (g *checkGroup) depDirs(ctx context.Context, pkgs []string) depGraph {
	format := "{{.ImportPath}}\t{{.Dir}}\t{{join .Deps \" \"}}\t{{if .Error}}E{{else if .DepsErrors}}D{{end}}"
	out, err := gateRun(ctx, g.root, "go", append([]string{"list", "-e", "-test", "-deps", "-f", format}, pkgs...)...)
	if err != nil {
		return depGraph{}
	}
	dirOf, depsOf, failed := g.parseDepList(out)
	dg := depGraph{dirOf: dirOf, deps: make(map[string][]string, len(dirOf)), loadFailed: map[string]bool{}}
	for ip, dir := range dirOf {
		for _, dep := range depsOf[ip] {
			if d, ok := dirOf[dep]; ok {
				dg.deps[dir] = append(dg.deps[dir], d)
			}
		}
	}
	for ip, kind := range failed { // a root cause: its own error (cycles included), or no failed production dependency
		if kind == "E" || !slices.ContainsFunc(depsOf[ip], func(d string) bool { return failed[d] != "" }) {
			dg.loadFailed[dirOf[ip]] = true
		}
	}
	return dg
}

// parseDepList reads depDirs' `go list` lines into import path to dir, import path to dependency ids, failed dirs.
func (g *checkGroup) parseDepList(out string) (dirOf map[string]string, depsOf map[string][]string, failed map[string]string) {
	root, err := filepath.EvalSymlinks(g.root)
	if err != nil {
		return nil, nil, nil
	}
	dirOf, depsOf, failed = map[string]string{}, map[string][]string{}, map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 || f[1] == "" { // an unresolvable import has no dir; its importers carry the failure
			continue
		}
		rel, _ := filepath.Rel(root, f[1])
		if strings.HasPrefix(rel, "..") { // go list kept the unresolved cwd, so the dir is under g.root itself
			rel, _ = filepath.Rel(g.root, f[1])
		}
		rel = filepath.ToSlash(rel)
		dirOf[f[0]], depsOf[f[0]] = rel, strings.Fields(f[2])
		if f[3] != "" && !strings.ContainsAny(f[0], " ") { // variant ids ("pkg [pkg.test]") hold a space and block nobody
			failed[f[0]] = f[3] // keyed by production import path: E own error, D a dependency's
		}
	}
	return dirOf, depsOf, failed
}
