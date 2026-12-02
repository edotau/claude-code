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

// StampKey computes sha256 over (pkgTreeOID, direct importer treeOIDs, goVersion, goFlags).
func StampKey(pkgTreeOID string, importerTreeOIDs []string, goVersion, goFlags string) string {
	sorted := slices.Clone(importerTreeOIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "pkg:%s\x00", strings.TrimSpace(pkgTreeOID))
	for _, oid := range sorted {
		_, _ = fmt.Fprintf(h, "imp:%s\x00", strings.TrimSpace(oid))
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
	impTrees := resolveImporterTrees(ctx, runner, rev, graph, impPath)
	return StampKey(pkgTree, impTrees, runtime.Version(), defaultGoFlags), true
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

func resolveImporterTrees(ctx context.Context, r *gitx.Runner, rev string, graph *PkgGraph, impPath string) []string {
	callers := graph.Reverse[impPath]
	out := make([]string, 0, len(callers))
	for _, caller := range callers {
		info, ok := graph.Packages[caller]
		if !ok {
			continue
		}
		if oid, ok := resolveSubtreeOID(ctx, runnerOrNil(r), rev, info.Dir); ok {
			out = append(out, oid)
		}
	}
	return out
}

func runnerOrNil(r *gitx.Runner) *gitx.Runner { return r }
