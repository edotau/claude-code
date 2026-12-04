package lane

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// maxOverlapPaths caps the shared paths listed per overlapping pair.
const maxOverlapPaths = 5

// Overlap is a pair of lanes whose owned or changed paths intersect.
type Overlap struct {
	A, B  string
	Paths []string // at most maxOverlapPaths, sorted
	More  int      // shared paths beyond Paths
}

// String renders the advisory line printed on stderr.
func (o Overlap) String() string {
	more := ""
	if o.More > 0 {
		more = fmt.Sprintf(" (+%d more)", o.More)
	}
	paths := make([]string, len(o.Paths))
	for i, p := range o.Paths {
		paths[i] = safePath(p)
	}
	return fmt.Sprintf("overlap: %s and %s both touch %s%s", o.A, o.B, strings.Join(paths, ", "), more)
}

// safePath quotes a path holding control characters so it cannot forge advisory lines or drive the terminal.
func safePath(p string) string {
	if strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) }) < 0 {
		return p
	}
	return strconv.Quote(p)
}

// CleanOwns normalizes owned paths to repo-relative slash form; keeps "." (root), drops empty/absolute/escaping.
func CleanOwns(in []string) []string {
	var out []string
	for _, p := range in {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		p = path.Clean(filepath.ToSlash(p))
		if path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") || slices.Contains(out, p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// Overlaps pairs lanes whose Owns plus changed files intersect; a lane with unreadable git state is skipped.
func Overlaps(ctx context.Context, metas []Meta) []Overlap {
	sets := make(map[string][]string, len(metas))
	var names []string
	for _, m := range metas {
		if set, ok := PathSet(ctx, m); ok {
			sets[m.Name] = set
			names = append(names, m.Name)
		}
	}
	var out []Overlap
	for i, a := range names {
		for _, b := range names[i+1:] {
			if shared := SharedPaths(sets[a], sets[b]); len(shared) > 0 {
				o := Overlap{A: a, B: b, Paths: shared}
				if len(shared) > maxOverlapPaths {
					o.Paths, o.More = shared[:maxOverlapPaths], len(shared)-maxOverlapPaths
				}
				out = append(out, o)
			}
		}
	}
	return out
}

// PathSet is m's owned, committed-since-base, modified and untracked paths; false when its git state is unreadable.
func PathSet(ctx context.Context, m Meta) ([]string, bool) {
	g := gitx.New(m.Path)
	changed, err := g.DiffNames(ctx, m.Base, "HEAD")
	if err != nil {
		return nil, false
	}
	status, err := g.StatusV2(ctx)
	if err != nil {
		return nil, false
	}
	untracked, err := g.Read(ctx, "--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, false
	}
	set := append(slices.Clone(m.Owns), changed...)
	set = append(set, textutil.SplitNUL(string(untracked))...)
	for _, e := range status {
		if e.XY == "??" { // collapsed untracked dirs; individual files come from ls-files
			continue
		}
		set = append(set, e.Path)
		if e.Orig != "" {
			set = append(set, e.Orig)
		}
	}
	return set, true
}

// SharedPaths returns the sorted, deduplicated paths where a covers b or b covers a (a directory covers its files).
func SharedPaths(a, b []string) []string {
	var out []string
	for _, x := range a {
		for _, y := range b {
			switch {
			case covers(x, y):
				out = append(out, y)
			case covers(y, x):
				out = append(out, x)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func covers(dir, p string) bool {
	return dir == "." || dir == p || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// LastActive is the newest of m's creation, HEAD commit and file mtimes in set; directories are skipped (their mtime
// does not move when a child is edited, and edited children are already in set from status).
func LastActive(ctx context.Context, m Meta, set []string) time.Time {
	last := m.CreatedAt
	if out, err := gitx.New(m.Path).Read(ctx, "log", "-1", "--format=%ct", "HEAD"); err == nil {
		if sec, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil && time.Unix(sec, 0).After(last) {
			last = time.Unix(sec, 0)
		}
	}
	for _, p := range set {
		if st, err := os.Stat(filepath.Join(m.Path, filepath.FromSlash(p))); err == nil && !st.IsDir() && st.ModTime().After(last) {
			last = st.ModTime()
		}
	}
	return last
}
