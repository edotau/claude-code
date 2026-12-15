package review

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const overlapFilePrefix = "file:"

// OverlapInput configures the optional codegraph overlap check between async findings and the next task's files.
type OverlapInput struct {
	Enabled   bool                `json:"enabled"`
	Repo      string              `json:"repo"`
	Findings  []subagents.Finding `json:"findings"`
	Bar       status.Severity     `json:"bar"`
	NextFiles []string            `json:"next_files"`
	Querier   graph.Querier       `json:"-"`
}

// OverlapSplit partitions findings into blocking bugs, disjoint async items and items held for the next task's end.
type OverlapSplit struct {
	Blocking         []subagents.Finding `json:"blocking"`
	Async            []subagents.Finding `json:"async"`
	Held             []subagents.Finding `json:"held"`
	OverlappingFiles []string            `json:"overlapping_files"`
	Overlaps         []graph.Overlap     `json:"overlaps"`
}

// SplitFindingsWithOverlap holds non-blocking findings that overlap NextFiles (direct path match or 1-hop
// graph.OpOverlaps) until that task lands, so the fix never runs ahead of it; Enabled false keeps severity gating.
func SplitFindingsWithOverlap(ctx context.Context, in OverlapInput) OverlapSplit {
	blocking, async := SplitBlockingFindings(in.Findings, in.Bar)
	out := OverlapSplit{
		Blocking:         nonNilFindings(blocking),
		Async:            nonNilFindings(async),
		Held:             []subagents.Finding{},
		OverlappingFiles: []string{},
		Overlaps:         []graph.Overlap{},
	}
	nextFiles := normalizePaths(in.NextFiles)
	if !in.Enabled || len(async) == 0 || len(nextFiles) == 0 {
		return out
	}
	asyncFiles := uniqueFindingFiles(async)
	hits := directOverlapSet(asyncFiles, nextFiles)
	graphHits, overlaps := queryGraphOverlaps(ctx, in.Querier, in.Repo, asyncFiles, nextFiles)
	for f := range graphHits {
		hits[f] = true
	}
	out.Overlaps = nonNilOverlaps(overlaps)
	return partitionByOverlap(out, async, hits)
}

func partitionByOverlap(out OverlapSplit, async []subagents.Finding, hits map[string]bool) OverlapSplit {
	var remAsync, held []subagents.Finding
	fileSet := map[string]bool{}
	for _, f := range async {
		rel := normalizePath(f.File)
		if rel != "" && hits[rel] {
			held = append(held, f)
			fileSet[rel] = true
			continue
		}
		remAsync = append(remAsync, f)
	}
	out.Async = nonNilFindings(remAsync)
	out.Held = nonNilFindings(held)
	for f := range fileSet {
		out.OverlappingFiles = append(out.OverlappingFiles, f)
	}
	slices.Sort(out.OverlappingFiles)
	return out
}

func queryGraphOverlaps(
	ctx context.Context, q graph.Querier, repo string, asyncFiles, nextFiles []string,
) (map[string]bool, []graph.Overlap) {
	hits := map[string]bool{}
	if q == nil || strings.TrimSpace(repo) == "" || len(asyncFiles) == 0 || len(nextFiles) == 0 {
		return hits, nil
	}
	tasks := make([]graph.TaskOwns, 0, len(asyncFiles)+1)
	tasks = append(tasks, graph.TaskOwns{ID: "next", Owns: nextFiles})
	for _, f := range asyncFiles {
		tasks = append(tasks, graph.TaskOwns{ID: overlapFilePrefix + f, Owns: []string{f}})
	}
	res, err := q.Query(ctx, graph.Query{
		Op: graph.OpOverlaps, Root: repo, Depth: 1, Limit: graph.Unbounded,
		NoHistory: true, ReadOnlySync: true, Tasks: tasks,
	}.Normalized())
	if err != nil {
		return hits, nil // R40 fail-open: cold/unavailable index never blocks reviews
	}
	var matched []graph.Overlap
	for _, ov := range res.Overlaps {
		if file, ok := overlapFileForNext(ov); ok {
			hits[file] = true
			matched = append(matched, ov)
		}
	}
	return hits, matched
}

func overlapFileForNext(ov graph.Overlap) (string, bool) {
	if ov.FromTask == "next" && strings.HasPrefix(ov.ToTask, overlapFilePrefix) {
		return strings.TrimPrefix(ov.ToTask, overlapFilePrefix), true
	}
	if ov.ToTask == "next" && strings.HasPrefix(ov.FromTask, overlapFilePrefix) {
		return strings.TrimPrefix(ov.FromTask, overlapFilePrefix), true
	}
	return "", false
}

// TouchesAny reports whether any landed file falls under one of the paths, directories or globs a hold names.
func TouchesAny(heldFor, landed []string) bool {
	return len(directOverlapSet(normalizePaths(landed), normalizePaths(heldFor))) > 0
}

func directOverlapSet(asyncFiles, nextFiles []string) map[string]bool {
	hits := map[string]bool{}
	for _, f := range asyncFiles {
		for _, n := range nextFiles {
			if directPathMatch(f, n) {
				hits[f] = true
				break
			}
		}
	}
	return hits
}

func directPathMatch(file, target string) bool {
	if file == target || target == "." {
		return true
	}
	if strings.HasPrefix(file, target+"/") || strings.HasPrefix(target, file+"/") {
		return true
	}
	if strings.ContainsAny(target, "*?[") {
		return layers.MatchGlob(target, file) || layers.MatchGlob(target, filepath.ToSlash(filepath.Dir(file)))
	}
	return false
}

func uniqueFindingFiles(findings []subagents.Finding) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range findings {
		rel := normalizePath(f.File)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

func normalizePaths(raw []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range raw {
		rel := normalizePath(p)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(filepath.Clean(p))
	return strings.TrimPrefix(p, "./")
}

func nonNilFindings(in []subagents.Finding) []subagents.Finding {
	if in == nil {
		return []subagents.Finding{}
	}
	return in
}

func nonNilOverlaps(in []graph.Overlap) []graph.Overlap {
	if in == nil {
		return []graph.Overlap{}
	}
	return in
}
