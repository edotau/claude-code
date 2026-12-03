package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Stamp records a content-addressed package test pass and its observed duration.
type Stamp struct {
	Key      string        `json:"key"`
	Passed   bool          `json:"passed"`
	Duration time.Duration `json:"duration"`
	At       time.Time     `json:"at"`
}

const defaultGoFlags = "-trimpath -buildvcs=false"

// StampKey computes sha256 over (pkgTreeOID, forward dependency/module OIDs, goVersion, goFlags).
func StampKey(pkgTreeOID string, depTreeOIDs []string, goVersion, goFlags string) string {
	sorted := slices.Clone(depTreeOIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "pkg:%s\x00", strings.TrimSpace(pkgTreeOID))
	for _, oid := range sorted {
		_, _ = fmt.Fprintf(h, "dep:%s\x00", strings.TrimSpace(oid))
	}
	_, _ = fmt.Fprintf(h, "goversion:%s\x00goflags:%s\x00", strings.TrimSpace(goVersion), strings.TrimSpace(goFlags))
	return hex.EncodeToString(h.Sum(nil))
}

func (g *Gate) stampsDir() string {
	base := strings.TrimSpace(g.CommonGitDir)
	if base == "" && strings.TrimSpace(g.MainDir) != "" {
		base = filepath.Join(g.MainDir, ".git")
	}
	return filepath.Join(base, "lanes", "stamps")
}

func (g *Gate) stampPath(key string) string {
	return filepath.Join(g.stampsDir(), key+".json")
}

func (g *Gate) readStamp(key string) (Stamp, bool) {
	if strings.TrimSpace(key) == "" {
		return Stamp{}, false
	}
	raw, err := os.ReadFile(g.stampPath(key))
	if err != nil {
		return Stamp{}, false
	}
	var st Stamp
	if err := json.Unmarshal(raw, &st); err != nil {
		return Stamp{}, false
	}
	return st, st.Key == key
}

func (g *Gate) writeStamp(st Stamp) error {
	if strings.TrimSpace(st.Key) == "" {
		return nil
	}
	dir := g.stampsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".stamp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, g.stampPath(st.Key))
}

type pkgStampPlan struct {
	arg, relDir string
	deps        []string
}

// packageStampKeys computes stamp keys for all pkgs using one batched git cat-file --batch-check lookup.
func (g *Gate) packageStampKeys(ctx context.Context, slotDir, commitOID string, graph *PkgGraph, pkgs []string) map[string]string {
	keys := make(map[string]string, len(pkgs))
	if graph == nil || len(pkgs) == 0 {
		return keys
	}
	rev := strings.TrimSpace(commitOID)
	if rev == "" {
		rev = "HEAD"
	}
	plans, specSet := planStampBatch(graph, rev, pkgs)
	if len(plans) == 0 {
		return keys
	}
	oids, ok := resolveBatchOIDs(ctx, gitx.New(slotDir), specSet)
	if !ok {
		return keys
	}
	modOID, hasMod := oids[rev+":go.mod"]
	if !hasMod {
		return keys
	}
	sumOID, hasSum := oids[rev+":go.sum"]
	goVer := runtime.Version()
	for _, p := range plans {
		if k, ok := buildPlanStampKey(rev, p.relDir, p.deps, graph, oids, modOID, sumOID, hasSum, goVer); ok {
			keys[p.arg] = k
		}
	}
	return keys
}

func planStampBatch(graph *PkgGraph, rev string, pkgs []string) ([]pkgStampPlan, map[string]struct{}) {
	dirToImp := make(map[string]string, len(graph.Packages))
	for imp, info := range graph.Packages {
		dirToImp[info.Dir] = imp
	}
	plans := make([]pkgStampPlan, 0, len(pkgs))
	specSet := map[string]struct{}{rev + ":go.mod": {}, rev + ":go.sum": {}}
	for _, arg := range pkgs {
		relDir := cleanPkgRelDir(arg)
		impPath, ok := dirToImp[relDir]
		if !ok {
			continue
		}
		deps := collectForwardDeps(graph, impPath)
		plans = append(plans, pkgStampPlan{arg: arg, relDir: relDir, deps: deps})
		specSet[treeSpec(rev, relDir)] = struct{}{}
		if relDir == writersPkgDir {
			specSet[treeSpec(rev, ".")] = struct{}{}
		}
		for _, dep := range deps {
			specSet[treeSpec(rev, graph.Packages[dep].Dir)] = struct{}{}
		}
	}
	return plans, specSet
}

func cleanPkgRelDir(pkgArg string) string {
	relDir := strings.TrimPrefix(filepath.ToSlash(pkgArg), "./")
	if relDir == "" {
		return "."
	}
	return relDir
}

func treeSpec(rev, relDir string) string {
	if relDir == "." || relDir == "" {
		return rev + "^{tree}"
	}
	return rev + ":" + relDir
}

func buildPlanStampKey(rev, relDir string, deps []string, graph *PkgGraph, oids map[string]string,
	modOID, sumOID string, hasSum bool, goVer string,
) (string, bool) {
	pkgTree, ok := oids[treeSpec(rev, relDir)]
	if !ok {
		return "", false
	}
	depTrees := make([]string, 0, len(deps)+2)
	for _, dep := range deps {
		oid, ok := oids[treeSpec(rev, graph.Packages[dep].Dir)]
		if !ok {
			return "", false
		}
		depTrees = append(depTrees, dep+"="+oid)
	}
	if relDir == writersPkgDir {
		// TestWriters scans the whole repo for writers, so any change must invalidate its stamp.
		repoTree, ok := oids[treeSpec(rev, ".")]
		if !ok {
			return "", false
		}
		depTrees = append(depTrees, "repo="+repoTree)
	}
	depTrees = append(depTrees, "go.mod="+modOID)
	if hasSum {
		depTrees = append(depTrees, "go.sum="+sumOID)
	}
	return StampKey(pkgTree, depTrees, goVer, defaultGoFlags), true
}

func resolveBatchOIDs(ctx context.Context, r *gitx.Runner, specSet map[string]struct{}) (map[string]string, bool) {
	specs := make([]string, 0, len(specSet))
	for s := range specSet {
		specs = append(specs, s)
	}
	var stdin bytes.Buffer
	for _, s := range specs {
		stdin.WriteString(s)
		stdin.WriteByte('\n')
	}
	cmd := r.Command(ctx, true, "cat-file", "--batch-check=%(objecttype) %(objectname)")
	cmd.Stdin = &stdin
	out, err := proc.OutputCapped(cmd)
	if err != nil {
		return nil, false
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(specs) {
		return nil, false
	}
	resolved := make(map[string]string, len(specs))
	for i, line := range lines {
		if strings.HasSuffix(line, " missing") {
			continue
		}
		_, oid, ok := strings.Cut(line, " ")
		if ok && oid != "" {
			resolved[specs[i]] = oid
		}
	}
	return resolved, true
}

func collectForwardDeps(graph *PkgGraph, impPath string) []string {
	info, ok := graph.Packages[impPath]
	if !ok {
		return nil
	}
	visited := map[string]bool{impPath: true}
	queue := slices.Concat(info.Imports, info.TestImports, info.XTestImports)
	var deps []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		depInfo, inMod := graph.Packages[cur]
		if !inMod {
			continue
		}
		visited[cur] = true
		deps = append(deps, cur)
		queue = append(queue, depInfo.Imports...)
	}
	slices.Sort(deps)
	return deps
}
