package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const goListTimeout = 30 * time.Second

// PkgInfo describes one Go package from go list.
type PkgInfo struct {
	ImportPath   string
	Dir          string
	Imports      []string
	TestImports  []string
	XTestImports []string
}

// PkgGraph caches the repository's Go package graph and reverse import map for a tree OID.
type PkgGraph struct {
	TreeOID  string
	Packages map[string]PkgInfo
	Reverse  map[string][]string
}

// ScopeResult reports the scoped Go packages to test, direct changed packages, or whether the full suite must run.
type ScopeResult struct {
	Full     bool
	Packages []string
	Changed  []string
	Reason   string
}

type rawGoPkg struct {
	ImportPath, Dir                             string
	Imports, TestImports, XTestImports          []string
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
	TestGoFiles, XTestGoFiles                   []string
}

// Scope computes changed Go packages and direct reverse importers between baseOID and commitOID.
func (g *Gate) Scope(ctx context.Context, slotDir, baseOID, commitOID string) (ScopeResult, error) {
	dir := slotDir
	if strings.TrimSpace(dir) == "" {
		dir = g.MainDir
	}
	runner := gitx.New(dir)
	names, err := runner.DiffNames(ctx, baseOID, commitOID)
	if err != nil {
		return ScopeResult{}, fmt.Errorf("gate: diff names %s..%s: %w", baseOID, commitOID, err)
	}
	if len(names) == 0 {
		return ScopeResult{Packages: []string{}, Changed: []string{}, Reason: "scoped"}, nil
	}
	treeOID, err := resolveTreeOID(ctx, runner, commitOID)
	if err != nil {
		return ScopeResult{}, err
	}
	graph, raw, err := g.loadGraph(ctx, dir, treeOID)
	if err != nil {
		return ScopeResult{}, err
	}
	changed, full, reason := mapChangedFiles(dir, graph, raw, names)
	direct := directChangedPkgs(graph, names)
	if full {
		return ScopeResult{Full: true, Changed: direct, Reason: reason}, nil
	}
	pkgs := withWritersCheck(graph, expandReverseDeps(graph, changed), names)
	return ScopeResult{Packages: pkgs, Changed: direct, Reason: "scoped"}, nil
}

// writersPkgDir holds TestWriters, the file-writer registry check (change-protocol item 5; owner exception, 2026-12-03).
const writersPkgDir = "internal/platform/schemas"

// withWritersCheck adds the writer-registry package when a non-test Go file changed and the repo has that package.
func withWritersCheck(graph *PkgGraph, pkgs, names []string) []string {
	arg := toPkgArg(writersPkgDir)
	if slices.Contains(pkgs, arg) || !slices.ContainsFunc(names, isNonTestGo) {
		return pkgs
	}
	for _, info := range graph.Packages {
		if filepath.ToSlash(info.Dir) == writersPkgDir {
			out := append(slices.Clone(pkgs), arg)
			slices.Sort(out)
			return out
		}
	}
	return pkgs
}

func isNonTestGo(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// directChangedPkgs returns the sorted ./<dir> args whose own directory holds a changed file (used for R21).
func directChangedPkgs(graph *PkgGraph, names []string) []string {
	if graph == nil {
		return []string{}
	}
	dirToPkg := make(map[string]string, len(graph.Packages))
	for _, info := range graph.Packages {
		dirToPkg[info.Dir] = info.ImportPath
	}
	seen := make(map[string]bool)
	for _, f := range names {
		f = filepath.ToSlash(strings.TrimPrefix(f, "./"))
		if imp := nearestOwnerPkg(dirToPkg, path.Dir(f), f, strings.HasSuffix(f, ".go")); imp != "" {
			seen[toPkgArg(graph.Packages[imp].Dir)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func resolveTreeOID(ctx context.Context, r *gitx.Runner, commitOID string) (string, error) {
	rev := strings.TrimSpace(commitOID)
	if rev == "" {
		rev = "HEAD"
	}
	oid, err := r.RevParse(ctx, rev+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("gate: resolve tree for %s: %w", rev, err)
	}
	return oid, nil
}

func (g *Gate) loadGraph(ctx context.Context, dir, treeOID string) (*PkgGraph, []rawGoPkg, error) {
	g.mu.Lock()
	if cached, ok := g.graphs[treeOID]; ok {
		raw := g.rawPkgs[treeOID]
		g.mu.Unlock()
		return cached, raw, nil
	}
	g.mu.Unlock()

	entry, err := g.sf.doCtx(ctx, treeOID, func() (graphEntry, error) {
		listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), goListTimeout)
		defer cancel()
		raw, err := runGoList(listCtx, dir)
		if err != nil {
			return graphEntry{}, err
		}
		pg, normRaw := buildPkgGraph(dir, treeOID, raw)
		return graphEntry{graph: pg, raw: normRaw}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	g.mu.Lock()
	g.graphs[treeOID] = entry.graph
	g.rawPkgs[treeOID] = entry.raw
	g.mu.Unlock()
	return entry.graph, entry.raw, nil
}

func runGoList(ctx context.Context, dir string) ([]rawGoPkg, error) {
	fields := "-json=ImportPath,Dir,Imports,TestImports,XTestImports,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,TestGoFiles,XTestGoFiles"
	cmd := exec.CommandContext(ctx, "go", "list", "-e", fields, "./...")
	cmd.Dir = dir
	cmd.Env = goCommandEnv(0)
	cmd.WaitDelay = proc.ExecWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("gate: go list ./...: %w", err)
	}
	stderr := newTailCap(maxGateDiagBytes)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("gate: go list ./...: %w", err)
	}
	pkgs, decErr := decodeGoList(stdout)
	waitErr := cmd.Wait()
	if waitErr != nil {
		return nil, fmt.Errorf("gate: go list ./...: %w (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	if decErr != nil {
		return nil, decErr
	}
	return pkgs, nil
}

func decodeGoList(r io.Reader) ([]rawGoPkg, error) {
	var pkgs []rawGoPkg
	dec := json.NewDecoder(r)
	for {
		var p rawGoPkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("gate: decode go list: %w", err)
		}
		pkgs = append(pkgs, p)
	}
}

func buildPkgGraph(dir, treeOID string, raw []rawGoPkg) (*PkgGraph, []rawGoPkg) {
	abs := resolveAbsDir(dir)
	pkgs := make(map[string]PkgInfo, len(raw))
	normRaw := make([]rawGoPkg, len(raw))
	for i, p := range raw {
		relDir := toRelSlash(abs, p.Dir)
		p.Dir = relDir
		normRaw[i] = p
		pkgs[p.ImportPath] = PkgInfo{
			ImportPath:   p.ImportPath,
			Dir:          relDir,
			Imports:      p.Imports,
			TestImports:  p.TestImports,
			XTestImports: p.XTestImports,
		}
	}
	rev := buildReverseMap(pkgs)
	return &PkgGraph{TreeOID: treeOID, Packages: pkgs, Reverse: rev}, normRaw
}

func buildReverseMap(pkgs map[string]PkgInfo) map[string][]string {
	revSet := make(map[string]map[string]bool, len(pkgs))
	for imp, info := range pkgs {
		for _, dep := range slices.Concat(info.Imports, info.TestImports, info.XTestImports) {
			if _, inMod := pkgs[dep]; !inMod || dep == imp {
				continue
			}
			if revSet[dep] == nil {
				revSet[dep] = make(map[string]bool)
			}
			revSet[dep][imp] = true
		}
	}
	rev := make(map[string][]string, len(revSet))
	for dep, callers := range revSet {
		list := make([]string, 0, len(callers))
		for c := range callers {
			list = append(list, c)
		}
		slices.Sort(list)
		rev[dep] = list
	}
	return rev
}

func resolveAbsDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func toRelSlash(rootAbs, pkgDir string) string {
	cleanPkg := pkgDir
	if resolved, err := filepath.EvalSymlinks(pkgDir); err == nil {
		cleanPkg = resolved
	}
	if r, err := filepath.Rel(rootAbs, cleanPkg); err == nil {
		return filepath.ToSlash(r)
	}
	return filepath.ToSlash(pkgDir)
}

func mapChangedFiles(slotDir string, graph *PkgGraph, raw []rawGoPkg, names []string) (map[string]bool, bool, string) {
	dirToPkg := make(map[string]string, len(graph.Packages))
	for _, info := range graph.Packages {
		dirToPkg[info.Dir] = info.ImportPath
	}
	changed := make(map[string]bool)
	reader := cachedFileReader()
	full, reason := false, ""
	for _, f := range names {
		f = filepath.ToSlash(strings.TrimPrefix(f, "./"))
		if f == "" {
			continue
		}
		fFull, fReason := classifyChangedFile(slotDir, dirToPkg, raw, f, reader, changed)
		if fFull && !full {
			full, reason = true, fReason
		}
	}
	return changed, full, reason
}

func classifyChangedFile(slotDir string, dirToPkg map[string]string, raw []rawGoPkg, f string, reader func(string) string, changed map[string]bool) (bool, string) {
	if isGoModOrSum(f) {
		return true, f + " changed"
	}
	if goDirRemoved(slotDir, f) {
		return true, "package directory removed: " + path.Dir(f)
	}
	owners := findFileOwners(slotDir, dirToPkg, raw, f, reader)
	if len(owners) == 0 {
		if !isDocOrDeletedGo(f) {
			return true, "unowned file: " + f
		}
		return false, ""
	}
	for _, imp := range owners {
		changed[imp] = true
	}
	return false, ""
}

// goDirRemoved reports a changed .go file whose directory holds no Go file in the slot: the package is gone.
func goDirRemoved(slotDir, f string) bool {
	if slotDir == "" || !strings.HasSuffix(f, ".go") {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(slotDir, filepath.FromSlash(path.Dir(f)))) // literal path: no glob characters
	if os.IsNotExist(err) {
		return true
	}
	return err == nil && !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasSuffix(e.Name(), ".go") })
}

func isGoModOrSum(f string) bool {
	base := path.Base(f)
	return base == "go.mod" || base == "go.sum"
}

func findFileOwners(slotDir string, dirToPkg map[string]string, raw []rawGoPkg, file string, read func(string) string) []string {
	var owners []string
	dir := path.Dir(file)
	isGo := strings.HasSuffix(file, ".go")
	if imp := nearestOwnerPkg(dirToPkg, dir, file, isGo); imp != "" {
		owners = append(owners, imp)
	}
	if isGo {
		return owners
	}
	for _, p := range raw {
		if p.Dir != "" && pkgRefersToFile(slotDir, p, file, read) && !slices.Contains(owners, p.ImportPath) {
			owners = append(owners, p.ImportPath)
		}
	}
	return owners
}

func nearestOwnerPkg(dirToPkg map[string]string, dir, file string, isGo bool) string {
	cur := dir
	for cur != "" && cur != "/" {
		if imp, ok := dirToPkg[cur]; ok {
			if cur == "." && dir != "." && !isGo && !strings.Contains("/"+file, "/testdata/") {
				return ""
			}
			return imp
		}
		if cur == "." {
			break
		}
		cur = path.Dir(cur)
	}
	return ""
}

func pkgRefersToFile(slotDir string, p rawGoPkg, file string, read func(string) string) bool {
	for _, e := range slices.Concat(p.EmbedFiles, p.TestEmbedFiles, p.XTestEmbedFiles) {
		if path.Join(p.Dir, filepath.ToSlash(e)) == file {
			return true
		}
	}
	fileDir := path.Dir(file)
	for _, t := range slices.Concat(p.TestGoFiles, p.XTestGoFiles) {
		src := read(filepath.Join(slotDir, filepath.FromSlash(p.Dir), t))
		if strings.Contains(src, file) || (fileDir != "." && strings.Contains(src, fileDir)) {
			return true
		}
	}
	return false
}

func isDocOrDeletedGo(file string) bool {
	if strings.HasSuffix(file, ".md") || strings.HasSuffix(file, ".txt") || strings.HasSuffix(file, ".go") {
		return true
	}
	return strings.HasPrefix(file, "docs/") || strings.Contains(file, "/docs/")
}

func cachedFileReader() func(string) string {
	cache := make(map[string]string)
	return func(p string) string {
		if s, ok := cache[p]; ok {
			return s
		}
		b, _ := os.ReadFile(p)
		cache[p] = string(b)
		return cache[p]
	}
}

func expandReverseDeps(graph *PkgGraph, changed map[string]bool) []string {
	pkgDirs := make(map[string]bool)
	for imp := range changed {
		if info, ok := graph.Packages[imp]; ok {
			pkgDirs[toPkgArg(info.Dir)] = true
		}
		for _, caller := range graph.Reverse[imp] {
			if info, ok := graph.Packages[caller]; ok {
				pkgDirs[toPkgArg(info.Dir)] = true
			}
		}
	}
	out := make([]string, 0, len(pkgDirs))
	for p := range pkgDirs {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func toPkgArg(relDir string) string {
	relDir = strings.TrimPrefix(filepath.ToSlash(relDir), "./")
	if relDir == "" || relDir == "." {
		return "."
	}
	return "./" + relDir
}
