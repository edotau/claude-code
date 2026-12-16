package docsweep

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	defaultDepth    = 1
	defaultMaxLanes = 4
	maxSweepLanes   = 8
)

// BuildScope expands subtree targets via codegraph, scans comments, and provisions disjoint worktree lanes when needed.
func BuildScope(ctx context.Context, q graph.Querier, in ScopeIn) (ScopeOut, error) {
	root := paths.RepoRootOrDir(in.Root)
	depth := defaultDepth
	if in.Depth != nil {
		depth = max(0, *in.Depth)
	}
	maxLanes := clampLanes(in.MaxLanes)
	rawTargets := append(append([]string(nil), in.Subtree...), in.Targets...)
	slug := sanitizeSweepSlug(in.Slug, rawTargets)
	targetBranch := resolveTargetBranch(ctx, root, in.TargetBranch)
	seeds := gatherSeedTargets(ctx, root, rawTargets, in.Diff)
	expanded := expandGraphSubtree(ctx, q, root, seeds, depth)
	scanRoot := collectorCheckout(ctx, root, slug)
	scanRep, err := analyze.ScanComments(ctx, analyze.CommentScanOptions{Root: scanRoot, Paths: expanded})
	if err != nil {
		return ScopeOut{}, err
	}
	out := ScopeOut{
		Root:           root,
		Slug:           slug,
		TargetBranch:   targetBranch,
		ChildLanes:     []string{},
		SubtreeRoots:   workflow.NonNil(seeds),
		TouchedFiles:   workflow.NonNil(collectTouchedFiles(scanRep, expanded)),
		DirtyFiles:     workflow.NonNil(scanRep.DirtyFiles),
		CleanSkipped:   scanRep.CleanFiles,
		ViolationCount: scanRep.ViolationCount,
		Slices:         []workflow.Slice{},
	}
	if in.DryRun || len(scanRep.DirtyFiles) == 0 {
		out.EarlyDone = true
		return out, nil
	}
	return provisionSweepLanes(ctx, q, out, scanRep.Violations, maxLanes)
}

// collectorLaneName names the lane a sweep with slug collects its workers' edits on.
func collectorLaneName(slug string) string { return "doc-sweep-" + slug }

// collectorCheckout is the existing collector lane's checkout, else root, so a later round scans what is left.
func collectorCheckout(ctx context.Context, root, slug string) string {
	ln, _, ok, err := lane.Load(ctx, root, ids.LaneName(collectorLaneName(slug)))
	if err != nil || !ok || ln.Path == "" {
		return root
	}
	if info, statErr := os.Stat(ln.Path); statErr != nil || !info.IsDir() {
		return root
	}
	return ln.Path
}

func provisionSweepLanes(
	ctx context.Context, q graph.Querier, out ScopeOut, violations []analyze.CommentSpan, maxLanes int,
) (ScopeOut, error) {
	parts := splitDirtyFiles(ctx, q, out.Root, out.DirtyFiles, maxLanes)
	collectorName := collectorLaneName(out.Slug)
	collector, _, err := lane.CreateOrReuse(ctx, out.Root, collectorName, out.TargetBranch, "", "", true, nil)
	if err != nil {
		return out, fmt.Errorf("create collector lane %s: %w", collectorName, err)
	}
	out.CollectorLane = string(collector.Name)
	out.CollectorDir = collector.Path
	out.CollectorBranch = collector.Branch
	byFile := groupViolationsByFile(violations)
	if len(parts) == 1 {
		key := sanitizeSliceKey(string(parts[0].ID))
		sl := buildSlice(key, out.CollectorLane, collector.Path, parts[0].Owns, byFile)
		out.LaneCount = 1
		out.SubtreeRoots = []string{sl.Dir}
		out.Slices = []workflow.Slice{sl}
		return out, nil
	}
	out.SubtreeRoots = make([]string, 0, len(parts))
	for _, part := range parts {
		key := sanitizeSliceKey(string(part.ID))
		childName := collectorName + "-" + key
		child, _, err := lane.CreateOrReuse(ctx, out.Root, childName, collector.Branch, "", "", true, nil)
		if err != nil {
			return out, fmt.Errorf("create child lane %s: %w", childName, err)
		}
		sl := buildSlice(key, string(child.Name), child.Path, part.Owns, byFile)
		out.ChildLanes = append(out.ChildLanes, string(child.Name))
		out.SubtreeRoots = append(out.SubtreeRoots, sl.Dir)
		out.Slices = append(out.Slices, sl)
	}
	out.LaneCount = len(out.Slices)
	return out, nil
}

func buildSlice(key, laneName, workdir string, owns []string, byFile map[string][]analyze.CommentSpan) workflow.Slice {
	var items []analyze.CommentSpan
	for _, f := range owns {
		items = append(items, byFile[f]...)
	}
	sub := commonSubtreeRoot(owns)
	return workflow.Slice{
		Key:     key,
		Dir:     sub,
		Workdir: workdir,
		Owns:    owns,
		Input: map[string]any{
			"subtree": sub, "lane": laneName, "worktree_dir": workdir, "owns": owns, "violations": items,
		},
	}
}

func commonSubtreeRoot(owns []string) string {
	if len(owns) == 0 {
		return "."
	}
	prefix := strings.Split(filepath.ToSlash(filepath.Dir(owns[0])), "/")
	for _, f := range owns[1:] {
		parts := strings.Split(filepath.ToSlash(filepath.Dir(f)), "/")
		limit := min(len(prefix), len(parts))
		idx := 0
		for idx < limit && prefix[idx] == parts[idx] {
			idx++
		}
		prefix = prefix[:idx]
		if len(prefix) == 0 {
			return "."
		}
	}
	joined := strings.Join(prefix, "/")
	if joined == "" {
		return "."
	}
	return joined
}

func groupViolationsByFile(violations []analyze.CommentSpan) map[string][]analyze.CommentSpan {
	grouped := map[string][]analyze.CommentSpan{}
	for _, v := range violations {
		grouped[v.File] = append(grouped[v.File], v)
	}
	return grouped
}

func splitDirtyFiles(ctx context.Context, q graph.Querier, root string, dirty []string, maxLanes int) []graph.Part {
	if q != nil && maxLanes > 1 && len(dirty) > 1 {
		res, err := q.Query(ctx, graph.Query{
			Op: graph.OpSplit, Root: root, Targets: dirty, MaxParts: maxLanes,
		}.Normalized())
		if err == nil && res.Split != nil && len(res.Split.Parts) > 0 {
			return filterPartsToDirty(res.Split.Parts, dirty)
		}
	}
	return []graph.Part{{ID: "w1-1", Wave: 1, Owns: dirty}}
}

func filterPartsToDirty(parts []graph.Part, dirty []string) []graph.Part {
	want := make(map[string]bool, len(dirty))
	for _, f := range dirty {
		want[f] = true
	}
	assigned := map[string]bool{}
	var out []graph.Part
	for _, p := range parts {
		var owns []string
		for _, f := range p.Owns {
			if want[f] && !assigned[f] {
				owns = append(owns, f)
				assigned[f] = true
			}
		}
		if len(owns) > 0 {
			cp := p
			cp.Owns = owns
			out = append(out, cp)
		}
	}
	var leftover []string
	for _, f := range dirty {
		if !assigned[f] {
			leftover = append(leftover, f)
		}
	}
	if len(leftover) > 0 {
		out = append(out, graph.Part{ID: "extra", Wave: len(out) + 1, Owns: leftover})
	}
	if len(out) == 0 {
		return []graph.Part{{ID: "w1-1", Wave: 1, Owns: dirty}}
	}
	return out
}

func gatherSeedTargets(ctx context.Context, root string, targets []string, diffRef string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		clean := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(p), "./"))
		if clean == "" || seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}
	for _, t := range targets {
		add(t)
	}
	if strings.TrimSpace(diffRef) != "" {
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"diff", "--name-only", strings.TrimSpace(diffRef)}})
		if err == nil {
			for line := range strings.SplitSeq(string(res.Stdout), "\n") {
				add(line)
			}
		}
	}
	if len(out) == 0 {
		return []string{"internal"}
	}
	return out
}

func expandGraphSubtree(ctx context.Context, q graph.Querier, root string, seeds []string, depth int) []string {
	seen := map[string]bool{}
	for _, s := range seeds {
		seen[s] = true
	}
	if q != nil && depth > 0 {
		res, err := q.Query(ctx, graph.Query{Op: graph.OpImpact, Root: root, Targets: seeds, Depth: depth}.Normalized())
		if err == nil {
			for _, hit := range res.Hits {
				if f := filepath.ToSlash(strings.TrimSpace(hit.Node.File)); f != "" {
					seen[f] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func collectTouchedFiles(rep analyze.CommentScanReport, expanded []string) []string {
	seen := map[string]bool{}
	for _, f := range rep.DirtyFiles {
		seen[f] = true
	}
	for _, sp := range rep.Spans {
		if sp.File != "" {
			seen[sp.File] = true
		}
	}
	if len(seen) == 0 {
		return expanded
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func resolveTargetBranch(ctx context.Context, root, explicit string) string {
	if b := strings.TrimSpace(explicit); b != "" {
		return strings.TrimPrefix(b, "refs/heads/")
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"rev-parse", "--abbrev-ref", "HEAD"}})
	if err == nil {
		if b := strings.TrimSpace(string(res.Stdout)); b != "" && b != "HEAD" {
			return b
		}
	}
	return "main"
}

func clampLanes(n int) int {
	if n <= 0 {
		return defaultMaxLanes
	}
	if n > maxSweepLanes {
		return maxSweepLanes
	}
	return n
}

func sanitizeSweepSlug(explicit string, targets []string) string {
	raw := cmp.Or(strings.TrimSpace(explicit), strings.Join(targets, "-"))
	if raw == "" {
		return time.Now().UTC().Format("20060102-150405")
	}
	slug := sanitizeSliceKey(raw)
	if len(slug) > 32 {
		return slug[:32]
	}
	return slug
}

func sanitizeSliceKey(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && b.String()[b.Len()-1] != '-':
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), "-")
	if cleaned == "" {
		return "slice"
	}
	return cleaned
}
