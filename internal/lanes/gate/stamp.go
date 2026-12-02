package gate

import (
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

func (g *Gate) packageStampKey(ctx context.Context, slotDir, commitOID string, graph *PkgGraph, pkgArg string) (string, bool) {
	if graph == nil {
		return "", false
	}
	relDir := strings.TrimPrefix(filepath.ToSlash(pkgArg), "./")
	if relDir == "" {
		relDir = "."
	}
	impPath, ok := findImportByDir(graph, relDir)
	if !ok {
		return "", false
	}
	runner := gitx.New(slotDir)
	rev := strings.TrimSpace(commitOID)
	if rev == "" {
		rev = "HEAD"
	}
	pkgTree, ok := resolveSubtreeOID(ctx, runner, rev, relDir)
	if !ok {
		return "", false
	}
	depTrees, ok := resolveDepTrees(ctx, runner, rev, graph, impPath)
	if !ok {
		return "", false
	}
	return StampKey(pkgTree, depTrees, runtime.Version(), defaultGoFlags), true
}

func findImportByDir(graph *PkgGraph, relDir string) (string, bool) {
	for imp, info := range graph.Packages {
		if info.Dir == relDir {
			return imp, true
		}
	}
	return "", false
}

func resolveSubtreeOID(ctx context.Context, r *gitx.Runner, rev, relDir string) (string, bool) {
	spec := rev + ":" + relDir
	if relDir == "." || relDir == "" {
		spec = rev + "^{tree}"
	}
	oid, err := r.RevParse(ctx, spec)
	if err != nil || oid == "" {
		return "", false
	}
	return oid, true
}

func resolveBlobOID(ctx context.Context, r *gitx.Runner, rev, file string) (string, bool) {
	oid, err := r.RevParse(ctx, rev+":"+file)
	if err != nil || oid == "" {
		return "", false
	}
	return oid, true
}

func resolveDepTrees(ctx context.Context, r *gitx.Runner, rev string, graph *PkgGraph, impPath string) ([]string, bool) {
	deps := collectForwardDeps(graph, impPath)
	out := make([]string, 0, len(deps)+2)
	for _, dep := range deps {
		oid, ok := resolveSubtreeOID(ctx, r, rev, graph.Packages[dep].Dir)
		if !ok {
			return nil, false
		}
		out = append(out, dep+"="+oid)
	}
	modOID, ok := resolveBlobOID(ctx, r, rev, "go.mod")
	if !ok {
		return nil, false
	}
	out = append(out, "go.mod="+modOID)
	if sumOID, ok := resolveBlobOID(ctx, r, rev, "go.sum"); ok {
		out = append(out, "go.sum="+sumOID)
	}
	return out, true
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
