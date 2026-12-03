package sweep

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

const (
	lockPrefix = "lanes:"
	poolLock   = "lanes:pool"
	trashDir   = ".trash"
	resolveDir = ".resolve"
)

// Candidate is a lane worktree considered for removal.
type Candidate struct {
	Path, Branch, HeadOID string
	Depth                 int
	Locked                bool
	LockReason            string
}

// realPath resolves symlinks best-effort so /var and /private/var compare equal.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// laneRel returns e's path relative to root when it is a removable lane worktree.
func laneRel(root string, e gitx.WorktreeEntry) (string, bool) {
	rel, err := filepath.Rel(root, realPath(e.Path))
	sep := string(filepath.Separator)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return "", false
	}
	if e.Bare || e.LockReason == poolLock || underDir(rel, trashDir) || underDir(rel, resolveDir) {
		return "", false
	}
	return rel, true
}

// underDir reports whether rel is dir itself or a path below it.
func underDir(rel, dir string) bool {
	return rel == dir || strings.HasPrefix(rel, dir+string(filepath.Separator))
}

// wanted reports whether the entry passes the OnlyNames filter.
func wanted(only []string, path, rel string) bool {
	if len(only) == 0 {
		return true
	}
	return slices.Contains(only, filepath.Base(path)) || slices.Contains(only, rel)
}

// listCandidates returns lane worktrees strictly inside lanesRoot, deepest first.
func listCandidates(ctx context.Context, g *gitx.Runner, opt SweepOptions) ([]Candidate, error) {
	entries, err := g.WorktreeList(ctx)
	if err != nil {
		return nil, err
	}
	root := realPath(opt.LanesRoot)
	var out []Candidate
	for _, e := range entries {
		rel, ok := laneRel(root, e)
		if !ok || !wanted(opt.OnlyNames, e.Path, rel) {
			continue
		}
		out = append(out, Candidate{Path: e.Path, Branch: e.Branch, HeadOID: e.Head,
			Depth: strings.Count(rel, string(filepath.Separator)), Locked: e.Locked, LockReason: e.LockReason})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth > out[j].Depth
		}
		return len(out[i].Path) > len(out[j].Path)
	})
	return out, nil
}

// lockHolder extracts pid and lock time (unix seconds) from a "lanes:pid=<pid>:start=<unix>:..." lock reason.
func lockHolder(reason string) (pid int, lockedAt int64, managed bool) {
	rest, ok := strings.CutPrefix(reason, lockPrefix)
	if !ok {
		return 0, 0, false
	}
	for f := range strings.SplitSeq(rest, ":") {
		if v, found := strings.CutPrefix(f, "pid="); found {
			n, err := strconv.Atoi(v)
			if err != nil {
				return 0, 0, false
			}
			pid = n
		} else if v, found := strings.CutPrefix(f, "start="); found {
			lockedAt, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return pid, lockedAt, true
}
