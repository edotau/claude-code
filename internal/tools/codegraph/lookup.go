package codegraph

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const defaultLookupLimit = 5

// Lookup queries the repo's existing codegraph SQLite DB (read-only, never syncs) for symbols or files matching
// query terms or activePaths. A missing index returns nil, nil so recall never fails on an unindexed repo.
func Lookup(ctx context.Context, stateDir, root, query string, activePaths []string, limit int) ([]memo.GraphHit, error) {
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	if limit <= 0 {
		limit = defaultLookupLimit
	}
	resolved, err := resolveRepoRoot(root)
	if err != nil {
		return nil, err
	}
	targets := lookupTargets(query, activePaths)
	if len(targets) == 0 {
		return nil, nil
	}
	res, err := NewService(stateDir).Query(ctx, graph.Query{
		Root:    resolved,
		Op:      graph.OpSymbol,
		Targets: targets,
		Limit:   limit,
		Sync:    graph.SyncSkip,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return toGraphHits(res, limit), nil
}

func resolveRepoRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		root = wd
	}
	return paths.RepoRootOrDir(root), nil
}

func lookupTargets(query string, activePaths []string) []string {
	var targets []string
	for _, p := range activePaths {
		if s := strings.TrimSpace(p); s != "" && !slices.Contains(targets, s) {
			targets = append(targets, s)
		}
	}
	// Preserve identifier case (e.g. ComputeSum) because codegraph symbol lookups match Go/TS symbol casing.
	fields := strings.FieldsFunc(query, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' && r != '/' && r != '-'
	})
	for _, word := range fields {
		if len(word) >= 3 && !slices.Contains(targets, word) {
			targets = append(targets, word)
		}
		if len(targets) >= 8 {
			break
		}
	}
	return targets
}

func toGraphHits(res graph.Result, limit int) []memo.GraphHit {
	seen := make(map[graph.NodeID]bool)
	var out []memo.GraphHit
	add := func(n graph.Node) {
		if n.ID == "" || seen[n.ID] || len(out) >= limit {
			return
		}
		seen[n.ID] = true
		out = append(out, memo.GraphHit{
			ID: n.ID, Kind: n.Kind, Name: n.Name, File: n.File, Line: n.Line, SymKind: n.SymKind, Sig: n.Sig,
		})
	}
	for _, h := range res.Hits {
		add(h.Node)
	}
	for _, n := range res.Nodes {
		add(n)
	}
	return out
}
