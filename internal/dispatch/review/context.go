package review

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// FileContext keeps exact depth-1 callers, implementers and layer findings beside one complete file diff.
type FileContext struct {
	Diff         gitx.FileDiff          `json:"diff"`
	Callers      []graph.Hit            `json:"callers,omitempty"`
	Implementers []graph.Hit            `json:"implementers,omitempty"`
	Violations   []graph.Violation      `json:"violations,omitempty"`
	Quality      []graph.QualityFinding `json:"quality,omitempty"`
}

// ReviewContext retains graph completeness metadata; Shards budget patch bytes only, not graph annotations.
type ReviewContext struct {
	Repo   string             `json:"repo"`
	Base   string             `json:"base"`
	Head   string             `json:"head"`
	Files  []FileContext      `json:"files"`
	Shards []DiffShard        `json:"shards"`
	Impact graph.Result       `json:"impact"`
	Check  *graph.CheckReport `json:"check"`
	Notes  []string           `json:"notes,omitempty"`
}

// BuildContext collects base..head and delegates all source analysis to q, so no Go source is parsed twice.
func BuildContext(ctx context.Context, q graph.Querier, repo, base, head string) (ReviewContext, error) {
	review := ReviewContext{Repo: repo, Base: base, Head: head}
	if q == nil {
		return review, errors.New("build review context: nil graph querier")
	}
	diffs, err := Collect(ctx, repo, base, head)
	if err != nil {
		return review, fmt.Errorf("review diff: %w", err)
	}
	return review.annotate(ctx, q, diffs)
}

// annotate fills a context seeded with Repo, Base, Head and optionally Check from diffs the caller already holds.
func (review ReviewContext) annotate(ctx context.Context, q graph.Querier, diffs []gitx.FileDiff) (ReviewContext, error) {
	repo := review.Repo
	if err := review.query(ctx, q); err != nil {
		return review, err
	}
	origins, err := impactOrigins(ctx, q, repo, review.Impact, &review.Notes)
	if err != nil {
		return review, err
	}
	idx := buildAnnotationIndex(repo, diffs, review.Impact, origins, review.Check)
	review.Files = make([]FileContext, len(diffs))
	for i, diff := range diffs {
		review.Files[i] = idx.annotateDiff(diff, repo, review.Impact, origins, review.Check)
	}
	review.Shards = Shard(diffs, DefaultShardBytes)
	if !review.Check.Complete {
		review.Notes = append(review.Notes, "layer check is incomplete; absence of findings is not a clean result")
	}
	return review, nil
}

// query runs the depth-1 impact query over the same range plus, unless Check is preset, a read-only layer check.
func (r *ReviewContext) query(ctx context.Context, q graph.Querier) error {
	impact, err := q.Query(ctx, graph.Query{Op: graph.OpImpact, Root: r.Repo, Diff: r.Base + ".." + r.Head,
		Depth: 1, ReadOnlySync: true, MinTier: graph.TierExact, Limit: graph.Unbounded, NoHistory: true})
	r.Impact = impact
	r.Notes = append(r.Notes, impact.Notes...)
	if err != nil {
		return fmt.Errorf("review impact: %w", err)
	}
	if r.Check != nil {
		return nil // the caller's static pre-pass already ran this layer check
	}
	check, err := q.Query(ctx, graph.Query{Op: graph.OpCheck, Root: r.Repo, ReadOnlySync: true})
	r.Check = check.Check
	r.Notes = append(r.Notes, check.Notes...)
	if errors.Is(err, graph.ErrNoRules) { // a repository without layers.toml is reviewed without the layer check
		r.Check = &graph.CheckReport{}
		r.Notes = append(r.Notes, "layer check skipped: the repository has no layers.toml")
		return nil
	}
	if err != nil {
		return fmt.Errorf("review layer check: %w", err)
	}
	if r.Check == nil {
		return errors.New("review layer check returned no report")
	}
	return nil
}

// Impact hits name their changed origin by ID; symbol lookup resolves that ID without a second AST implementation.
func impactOrigins(ctx context.Context, q graph.Querier, root string, impact graph.Result,
	notes *[]string) (map[graph.NodeID]string, error) {
	origins := make(map[graph.NodeID]string, len(impact.Nodes))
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

type annotationIndex struct {
	callers        map[string][]graph.Hit
	implementers   map[string][]graph.Hit
	fileViolations map[string][]graph.Violation
	pkgViolations  map[string][]graph.Violation
	quality        map[string][]graph.QualityFinding
}

func buildAnnotationIndex(
	root string, diffs []gitx.FileDiff, impact graph.Result, origins map[graph.NodeID]string, check *graph.CheckReport,
) annotationIndex {
	var idx annotationIndex
	if len(diffs) == 0 {
		return idx
	}
	cleanRoot := filepath.Clean(root)
	slashRoot := filepath.ToSlash(cleanRoot)
	changedFiles, changedPkgs := diffPathSets(diffs)
	idx.indexHits(cleanRoot, slashRoot, changedFiles, impact.Hits, origins)
	idx.indexViolations(cleanRoot, slashRoot, changedFiles, changedPkgs, impact.Snapshot.Module, check.Violations)
	idx.indexQuality(cleanRoot, slashRoot, changedFiles, check.Quality)
	return idx
}

func diffPathSets(diffs []gitx.FileDiff) (files, pkgs map[string]bool) {
	files = make(map[string]bool, len(diffs)*2)
	pkgs = make(map[string]bool, len(diffs))
	for _, d := range diffs {
		if d.OldPath != "" {
			files[d.OldPath] = true
			pkgs[path.Dir(d.OldPath)] = true
		}
		if d.NewPath != "" {
			files[d.NewPath] = true
			pkgs[path.Dir(d.NewPath)] = true
		}
	}
	return files, pkgs
}

func (idx *annotationIndex) indexHits(
	cleanRoot, slashRoot string, changedFiles map[string]bool, hits []graph.Hit, origins map[graph.NodeID]string,
) {
	if len(hits) == 0 {
		return
	}
	normOrigins := make(map[graph.NodeID]string, len(origins))
	for id, raw := range origins {
		if rel := normalizeRepoRel(cleanRoot, slashRoot, raw); changedFiles[rel] {
			normOrigins[id] = rel
		}
	}
	for _, hit := range hits {
		if !exactRelation(hit) {
			continue
		}
		rel := normOrigins[hit.From]
		if rel == "" {
			continue
		}
		if hit.Via == graph.EdgeCalls {
			if idx.callers == nil {
				idx.callers = make(map[string][]graph.Hit, len(normOrigins))
			}
			idx.callers[rel] = append(idx.callers[rel], hit)
		} else {
			if idx.implementers == nil {
				idx.implementers = make(map[string][]graph.Hit, len(normOrigins))
			}
			idx.implementers[rel] = append(idx.implementers[rel], hit)
		}
	}
}

func (idx *annotationIndex) indexViolations(
	cleanRoot, slashRoot string, changedFiles, changedPkgs map[string]bool, module string, violations []graph.Violation,
) {
	for _, v := range violations {
		if v.File != "" {
			if rel := normalizeRepoRel(cleanRoot, slashRoot, v.File); changedFiles[rel] {
				if idx.fileViolations == nil {
					idx.fileViolations = make(map[string][]graph.Violation, 8)
				}
				idx.fileViolations[rel] = append(idx.fileViolations[rel], v)
			}
			continue
		}
		if pkg, ok := violationPkgRel(module, v); ok && changedPkgs[pkg] {
			if idx.pkgViolations == nil {
				idx.pkgViolations = make(map[string][]graph.Violation, 8)
			}
			idx.pkgViolations[pkg] = append(idx.pkgViolations[pkg], v)
		}
	}
}

func (idx *annotationIndex) indexQuality(
	cleanRoot, slashRoot string, changedFiles map[string]bool, quality []graph.QualityFinding,
) {
	for _, q := range quality {
		rel := normalizeRepoRel(cleanRoot, slashRoot, q.File)
		if !changedFiles[rel] {
			continue
		}
		if idx.quality == nil {
			idx.quality = make(map[string][]graph.QualityFinding, len(changedFiles))
		}
		idx.quality[rel] = append(idx.quality[rel], q)
	}
}

func (idx annotationIndex) annotateDiff(
	diff gitx.FileDiff, root string, impact graph.Result, origins map[graph.NodeID]string, check *graph.CheckReport,
) FileContext {
	// Renames with distinct OldPath and NewPath preserve exact input slice order via direct scan.
	if diff.OldPath != "" && diff.NewPath != "" && diff.OldPath != diff.NewPath {
		return annotateFile(diff, root, impact, origins, check)
	}
	key := diff.NewPath
	if key == "" {
		key = diff.OldPath
	}
	fc := FileContext{
		Diff:         diff,
		Callers:      idx.callers[key],
		Implementers: idx.implementers[key],
		Quality:      idx.quality[key],
	}
	if fv := idx.fileViolations[key]; len(fv) > 0 {
		fc.Violations = append(fc.Violations, fv...)
	}
	if key != "" {
		if pv := idx.pkgViolations[path.Dir(key)]; len(pv) > 0 {
			fc.Violations = append(fc.Violations, pv...)
		}
	}
	return fc
}

func normalizeRepoRel(cleanRoot, slashRoot, file string) string {
	if file == "" {
		return ""
	}
	if filepath.IsAbs(file) {
		if filepath.Separator == '/' && strings.HasPrefix(file, slashRoot+"/") {
			sub := file[len(slashRoot)+1:]
			if sub != "" && !strings.Contains(sub, "//") && !strings.Contains(sub, "/.") &&
				!strings.HasPrefix(sub, "./") && !strings.HasSuffix(sub, "/") {
				return sub
			}
		}
		rel, err := filepath.Rel(cleanRoot, file)
		if err != nil {
			return ""
		}
		return filepath.ToSlash(filepath.Clean(rel))
	}
	if filepath.Separator == '/' && file != "." && !strings.Contains(file, "//") &&
		!strings.Contains(file, "/.") && !strings.HasPrefix(file, "./") && !strings.HasSuffix(file, "/") {
		return file
	}
	return filepath.ToSlash(filepath.Clean(file))
}

func violationPkgRel(module string, violation graph.Violation) (string, bool) {
	if module == "" || violation.From.Kind() != graph.NodePackage {
		return "", false
	}
	pkg := violation.From.Value()
	if pkg == module {
		return ".", true
	}
	if suffix, ok := strings.CutPrefix(pkg, module+"/"); ok {
		return suffix, true
	}
	return "", false
}

func annotateFile(diff gitx.FileDiff, root string, impact graph.Result, origins map[graph.NodeID]string,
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

func matchesFile(diff gitx.FileDiff, root, file string) bool {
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

func violationMatches(diff gitx.FileDiff, root, module string, violation graph.Violation) bool {
	if violation.File != "" {
		return matchesFile(diff, root, violation.File)
	}
	pkg, ok := violationPkgRel(module, violation)
	if !ok {
		return false
	}
	return diff.OldPath != "" && filepath.ToSlash(filepath.Dir(diff.OldPath)) == pkg ||
		diff.NewPath != "" && filepath.ToSlash(filepath.Dir(diff.NewPath)) == pkg
}
