package diff

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// FileContext keeps exact graph evidence beside a complete file diff or one oversized-file fragment.
type FileContext struct {
	Diff         FileDiff               `json:"diff"`
	Callers      []graph.Hit            `json:"callers,omitempty"`
	Implementers []graph.Hit            `json:"implementers,omitempty"`
	Violations   []graph.Violation      `json:"violations,omitempty"`
	Quality      []graph.QualityFinding `json:"quality,omitempty"`
}

// ReviewContext retains graph completeness metadata; maxBytes budgets patch bytes, not graph annotations.
type ReviewContext struct {
	RepoRoot string             `json:"repo_root"`
	RevRange string             `json:"rev_range"`
	Files    []FileContext      `json:"files"`
	Shards   [][]FileContext    `json:"shards"`
	Impact   graph.Result       `json:"impact"`
	Check    *graph.CheckReport `json:"check"`
	Notes    []string           `json:"notes,omitempty"`
}

// BuildContext delegates all source analysis to the supplied querier; findings remain report-only.
func BuildContext(ctx context.Context, q graph.Querier, repoRoot, revRange string,
	diffs []FileDiff, maxBytes int) (ReviewContext, error) {
	review := ReviewContext{RepoRoot: repoRoot, RevRange: revRange}
	if q == nil {
		return review, errors.New("build review context: nil graph querier")
	}
	impact, err := q.Query(ctx, graph.Query{Op: graph.OpImpact, Root: repoRoot, Diff: revRange,
		Depth: 1, ReadOnlySync: true, MinTier: graph.TierExact, Limit: graph.Unbounded, NoHistory: true})
	review.Impact = impact
	review.Notes = append(review.Notes, impact.Notes...)
	if err != nil {
		return review, fmt.Errorf("review impact: %w", err)
	}
	check, err := q.Query(ctx, graph.Query{Op: graph.OpCheck, Root: repoRoot, ReadOnlySync: true})
	review.Check = check.Check
	review.Notes = append(review.Notes, check.Notes...)
	if err != nil {
		return review, fmt.Errorf("review layer check: %w", err)
	}
	if review.Check == nil {
		return review, errors.New("review layer check returned no report")
	}
	origins, err := impactOrigins(ctx, q, repoRoot, impact, &review.Notes)
	if err != nil {
		return review, err
	}
	for _, diff := range diffs {
		review.Files = append(review.Files, annotateFile(diff, repoRoot, impact, origins, review.Check))
	}
	for _, shard := range ShardByBudget(diffs, maxBytes) {
		var files []FileContext
		for _, diff := range shard {
			files = append(files, annotateFile(diff, repoRoot, impact, origins, review.Check))
		}
		review.Shards = append(review.Shards, files)
	}
	if !review.Check.Complete {
		review.Notes = append(review.Notes, "layer check is incomplete; absence of findings is not a clean result")
	}
	return review, nil
}

// Impact hits name their changed origin by ID; symbol lookup resolves that ID without a second AST implementation.
func impactOrigins(ctx context.Context, q graph.Querier, root string, impact graph.Result,
	notes *[]string) (map[graph.NodeID]string, error) {
	origins := make(map[graph.NodeID]string)
	for _, node := range impact.Nodes {
		origins[node.ID] = nodeFile(node)
	}
	var targets []string
	for _, hit := range impact.Hits {
		if !exactRelation(hit) {
			continue
		}
		if hit.From.Kind() == graph.NodeFile {
			origins[hit.From] = hit.From.Value()
		} else if origins[hit.From] == "" {
			targets = append(targets, string(hit.From))
		}
	}
	if len(targets) == 0 {
		return origins, nil
	}
	slices.Sort(targets)
	result, err := q.Query(ctx, graph.Query{Op: graph.OpSymbol, Root: root, Targets: slices.Compact(targets),
		Sync: graph.SyncSkip, ReadOnlySync: true, Limit: graph.Unbounded})
	if err != nil {
		return origins, fmt.Errorf("resolve impact origins: %w", err)
	}
	*notes = append(*notes, result.Notes...)
	for _, unresolved := range result.Unresolved {
		*notes = append(*notes, "impact origin unresolved: "+unresolved)
	}
	for _, node := range result.Nodes {
		origins[node.ID] = nodeFile(node)
	}
	return origins, nil
}

func exactRelation(hit graph.Hit) bool {
	return hit.Tier == graph.TierExact && hit.Depth == 1 &&
		(hit.Via == graph.EdgeCalls || hit.Via == graph.EdgeImplements)
}

func nodeFile(node graph.Node) string {
	if node.File != "" {
		return node.File
	}
	return node.Path
}

func annotateFile(diff FileDiff, root string, impact graph.Result, origins map[graph.NodeID]string,
	check *graph.CheckReport) FileContext {
	file := FileContext{Diff: diff}
	for _, hit := range impact.Hits {
		if !exactRelation(hit) || !matchesFile(diff, root, origins[hit.From]) {
			continue
		}
		if hit.Via == graph.EdgeCalls {
			file.Callers = append(file.Callers, hit)
		} else {
			file.Implementers = append(file.Implementers, hit)
		}
	}
	for _, violation := range check.Violations {
		if violationMatches(diff, root, impact.Snapshot.Module, violation) {
			file.Violations = append(file.Violations, violation)
		}
	}
	for _, finding := range check.Quality {
		if matchesFile(diff, root, finding.File) {
			file.Quality = append(file.Quality, finding)
		}
	}
	return file
}

func matchesFile(diff FileDiff, root, file string) bool {
	if file == "" {
		return false
	}
	if filepath.IsAbs(file) {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return false
		}
		file = rel
	}
	file = filepath.ToSlash(filepath.Clean(file))
	return file == diff.OldPath || file == diff.NewPath
}

func violationMatches(diff FileDiff, root, module string, violation graph.Violation) bool {
	if violation.File != "" {
		return matchesFile(diff, root, violation.File)
	}
	if module == "" || violation.From.Kind() != graph.NodePackage {
		return false
	}
	pkg := violation.From.Value()
	if pkg == module {
		pkg = "."
	} else if suffix, ok := strings.CutPrefix(pkg, module+"/"); ok {
		pkg = suffix
	} else {
		return false
	}
	return diff.OldPath != "" && filepath.ToSlash(filepath.Dir(diff.OldPath)) == pkg ||
		diff.NewPath != "" && filepath.ToSlash(filepath.Dir(diff.NewPath)) == pkg
}
