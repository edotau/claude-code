package plans

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/codegraph"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	partitionDirectLimit = 5  // Small expanded scopes do not need a separate leaf.
	partitionMinNodes    = 3  // Descend until there is enough independent work to fan out.
	partitionMaxNodes    = 5  // Bound orchestration overhead by combining the smaller roots.
	partitionMaxDepth    = 3  // Avoid fragmenting a deep tree indefinitely.
	partitionLargeLimit  = 15 // Split larger swarms into chunks of at most 15 packages; never blocks.
	partitionCrossModule = 4  // Packages at which the plan review becomes a carried codex ask.
)

// PipelinePhase is one row of agent/phases.json, the Phases table of rules/workflow-tree.md.
type PipelinePhase struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Agent  string `json:"agent"`
	Output string `json:"output"`
	Gate   string `json:"gate"`
}

var (
	directPhases = []string{"2", "7", "8", "9"}
	swarmPhases  = []string{"1", "2", "4", "6", "7", "8", "9", "10"}
)

// setPhases fills Phases, PhaseRows and PlanReview from Mode and Counts.
func (r *PartitionResult) setPhases() error {
	var rows []PipelinePhase
	if err := json.Unmarshal(assets.PipelinePhases(), &rows); err != nil {
		return fmt.Errorf("agent/phases.json: %w", err)
	}
	r.Phases = slices.Clone(directPhases)
	if r.Mode == "swarm" {
		r.Phases, r.PlanReview = slices.Clone(swarmPhases), "inline"
		if r.Counts.Packages >= partitionCrossModule {
			r.PlanReview = "codex"
		}
	}
	for _, row := range rows {
		if slices.Contains(r.Phases, row.ID) {
			r.PhaseRows = append(r.PhaseRows, row)
		}
	}
	return nil
}

// PartitionCounts describes the expanded file set, not the number of input arguments.
type PartitionCounts struct {
	Files       int `json:"files"`
	Directories int `json:"directories"`
	Packages    int `json:"packages"`
}

// WorkPartition owns only its listed files; Root is a label, not a directory ownership claim.
type WorkPartition struct {
	Root       string   `json:"root"`
	FileCount  int      `json:"file_count"`
	Owns       []string `json:"owns"`
	IntraEdges int      `json:"intra_edges,omitempty"` // internal import edges staying inside this partition
	Wave       int      `json:"wave,omitempty"`        // 1 = foundation hub wave, 2 = downstream wave; 0 when single-wave
	IsHub      bool     `json:"hub,omitempty"`         // true when this partition isolates high-fan-in hubs
	Callers    []string `json:"callers,omitempty"`     // external importing package dirs outside this partition
}

// GraphMetrics summarizes cross-partition coupling when Partition splits by codegraph edges.
type GraphMetrics struct {
	IntraEdges       int                  `json:"intra_edges"`
	CrossEdges       int                  `json:"cross_edges"`
	NonHubIntraEdges int                  `json:"non_hub_intra_edges"`
	NonHubCrossEdges int                  `json:"non_hub_cross_edges"`
	Hubs             []string             `json:"hubs,omitempty"`
	Edges            []codegraph.PartEdge `json:"edges,omitempty"`
	Truncated        bool                 `json:"truncated,omitempty"` // the index hit the sync file cap: coupling may be undercounted
	Warning          string               `json:"warning,omitempty"`
}

// PartitionResult is deterministic for an unchanged filesystem; Large never blocks partitioning.
type PartitionResult struct {
	Mode       string                 `json:"mode"`
	Counts     PartitionCounts        `json:"counts"`
	Large      bool                   `json:"large"`
	Phases     []string               `json:"phases,omitempty"`      // pipeline phase ids that apply (Scope tiers); 3 and 5 stay a session choice
	PlanReview string                 `json:"plan_review,omitempty"` // inline|codex: codex at partitionCrossModule packages
	PhaseRows  []PipelinePhase        `json:"phase_rows,omitempty"`  // the Phases table rows for Phases
	Chunks     int                    `json:"chunks"`                // partitions of a swarm: each covers at most partitionLargeLimit packages
	Waves      int                    `json:"waves"`                 // dispatch rounds of Chunks at the caller's slot size, set by WithWaves
	Partitions []WorkPartition        `json:"partitions"`
	Strategy   *Strategy              `json:"strategy,omitempty"`      // Go-computed execution strategy; a caller overrides only with a reason
	SubtreeIdx []wire.SubtreeContract `json:"subtree_index,omitempty"` // per-directory skeleton: Go fills path, interface, side effects, key files
	Graph      *GraphMetrics          `json:"graph,omitempty"`         // populated by PartitionGraph: coupling metrics and detected hubs
	dirs       []string               // directories named as inputs: only these may render as a whole-directory own
	truncated  bool                   // the synced graph hit the codegraph file cap
}

// Partition splits scopes with the incremental codegraph by default to minimize cross-partition coupling.
func Partition(repoRoot string, inputs []string) (PartitionResult, error) {
	return partitionCore(repoRoot, inputs, true)
}

// PartitionByDir splits scopes strictly by directory depth without graph-based clustering (--by-dir).
func PartitionByDir(repoRoot string, inputs []string) (PartitionResult, error) {
	return partitionCore(repoRoot, inputs, false)
}

func partitionCore(repoRoot string, inputs []string, useGraph bool) (PartitionResult, error) {
	result := PartitionResult{Mode: "direct", Partitions: []WorkPartition{}}
	if len(inputs) == 0 {
		return result, errors.New("partition: supply at least one repo-relative path")
	}
	if err := validatePartitionRoot(repoRoot); err != nil {
		return result, err
	}
	files, bases, dirs, err := partitionFiles(repoRoot, inputs)
	if err != nil {
		return result, err
	}
	result.Counts, result.dirs = partitionCounts(files), dirs
	result.Large = result.Counts.Packages > partitionLargeLimit
	if len(files) == 0 {
		return result, nil
	}
	ctx := context.Background()
	g, stats, err := maybeOpenGraph(ctx, repoRoot, files, useGraph)
	if err != nil {
		return result, err
	}
	result.truncated = stats.Truncated
	if g != nil {
		defer g.Close()
	}
	if err := result.assignPartitions(ctx, g, partitionAncestor(bases), files, useGraph); err != nil {
		return result, err
	}
	result.setStrategy(ctx, g, files)
	if err := result.setPhases(); err != nil {
		return result, err
	}
	return result, partitionDisjoint(result.Partitions)
}

func maybeOpenGraph(ctx context.Context, repoRoot string, files []string, useGraph bool) (*codegraph.Graph, codegraph.SyncStats, error) {
	if !useGraph && !hasProdGo(files) {
		return nil, codegraph.SyncStats{}, nil
	}
	g, stats, err := openSyncedGraph(ctx, repoRoot, useGraph)
	if err != nil && !useGraph {
		return nil, codegraph.SyncStats{}, nil
	}
	return g, stats, err
}

func validatePartitionRoot(repoRoot string) error {
	root, err := os.Lstat(repoRoot)
	if err != nil {
		return fmt.Errorf("partition root: %w", err)
	}
	if !root.IsDir() {
		return fmt.Errorf("partition root %q is not a directory (symlinks are not followed)", repoRoot)
	}
	return nil
}

func hasProdGo(files []string) bool {
	return slices.ContainsFunc(files, func(f string) bool { return path.Ext(f) == ".go" && isCodeFile(f) })
}

func (r *PartitionResult) assignPartitions(ctx context.Context, g *codegraph.Graph, base string, files []string, useGraph bool) error {
	r.Partitions = []WorkPartition{{Root: base, FileCount: len(files), Owns: files}}
	// One directory is one leaf-sized task however many files it holds: parallel writers in a package collide.
	if r.Counts.Directories <= 1 || (r.Counts.Files <= partitionDirectLimit && r.Counts.Packages <= 1) {
		return nil
	}
	r.Mode = "swarm"
	if useGraph && g != nil {
		cut, err := g.Partition(ctx, files, codegraph.PartitionOpts{
			MinParts:    partitionMinNodes,
			MaxParts:    partitionMaxNodes,
			MaxPackages: partitionLargeLimit,
			IsolateHubs: true,
		})
		if err != nil {
			return err
		}
		parts := make([]WorkPartition, 0, len(cut.Parts))
		for _, pt := range cut.Parts {
			parts = append(parts, WorkPartition{
				Root: pt.Root, FileCount: len(pt.Files), Owns: pt.Files,
				IntraEdges: pt.IntraEdges, Wave: pt.Wave, IsHub: pt.IsHub, Callers: pt.Callers,
			})
		}
		var first []int
		r.Partitions, first = partitionChunksIndexed(parts)
		r.Graph = &GraphMetrics{
			IntraEdges:       cut.IntraEdges,
			CrossEdges:       cut.CrossEdges,
			NonHubIntraEdges: cut.NonHubIntraEdges,
			NonHubCrossEdges: cut.NonHubCrossEdges,
			Hubs:             cut.Hubs,
			Truncated:        r.truncated,
		}
		var remapped bool
		r.Graph.Edges, remapped = remapPartEdges(cut.Edges, first, len(r.Partitions))
		var notes []string
		if r.truncated {
			notes = append(notes, truncatedGraphNote)
		}
		if remapped {
			notes = append(notes, splitEdgesNote)
		}
		r.Graph.Warning = strings.Join(notes, "; ")
	} else {
		r.Partitions = partitionChunks(partitionRoots(base, files))
	}
	r.Chunks = len(r.Partitions)
	return nil
}

// truncatedGraphNote warns that graph results cover only the files indexed before the sync cap.
var truncatedGraphNote = fmt.Sprintf("codegraph index stopped at the %d-file cap; edges and indirect overlaps "+
	"involving unindexed files are missing", codegraph.DefaultMaxSyncFiles)

// openSyncedGraph returns the synced graph and its SyncStats; Truncated marks an incomplete index.
func openSyncedGraph(ctx context.Context, repoRoot string, withCochange bool) (*codegraph.Graph, codegraph.SyncStats, error) {
	var (
		g     *codegraph.Graph
		stats codegraph.SyncStats
		err   error
	)
	// A CheckoutOf error or empty top means a non-git root, which intentionally indexes in memory.
	if top, _ := paths.CheckoutOf(repoRoot); top != "" {
		g, err = codegraph.Open(ctx, repoRoot)
	} else {
		g, err = codegraph.OpenMemory(ctx, repoRoot)
	}
	if err != nil {
		return nil, stats, err
	}
	stats, err = g.SyncWith(ctx, codegraph.SyncOpts{SkipCochange: !withCochange})
	if err != nil {
		_ = g.Close()
		return nil, stats, err
	}
	return g, stats, nil
}

// Strategy is the execution plan Go derives from the counts; the model may override it only with a reason.
type Strategy struct {
	Class      string   `json:"class"`      // small|medium|large; trivial (1–2 lines) and epic are the session's override
	Mode       string   `json:"mode"`       // direct|fanout|swarm
	Partitions []string `json:"partitions"` // partition roots
	Workers    int      `json:"workers"`
	Worktrees  int      `json:"worktrees"`
	Waves      int      `json:"waves,omitempty"` // swarm only: ceil(partitions/swarmMaxWorkers) when they run in waves
}

// Swarm runs 3–5 workers (Core directives 3); more partitions queue in waves.
const (
	swarmMinWorkers = 3
	swarmMaxWorkers = 5
)

// setStrategy fills Strategy and SubtreeIdx once Partitions are final; it never fails the partition.
func (r *PartitionResult) setStrategy(ctx context.Context, g *codegraph.Graph, files []string) {
	s := Strategy{Class: strategyClass(r.Counts), Partitions: []string{}, Workers: 0, Worktrees: 1}
	for _, p := range r.Partitions {
		s.Partitions = append(s.Partitions, p.Root)
	}
	switch { // Core directives 3: direct work has no leaf; fan-out and swarm give each disjoint partition one
	case s.Class == "small" || len(s.Partitions) < 2: // one partition has nothing disjoint to fan out
		s.Mode = "direct"
	case s.Class == "medium":
		s.Mode, s.Workers, s.Worktrees = "fanout", len(s.Partitions), len(s.Partitions)
	case len(s.Partitions) < swarmMinWorkers: // large, but too few partitions for a swarm
		s.Mode, s.Workers, s.Worktrees = "fanout", len(s.Partitions), len(s.Partitions)
	default:
		n := len(s.Partitions)
		s.Mode, s.Workers, s.Worktrees = "swarm", min(n, swarmMaxWorkers), n
		if n > swarmMaxWorkers {
			s.Waves = (n + swarmMaxWorkers - 1) / swarmMaxWorkers
		}
	}
	r.Strategy = &s
	if g != nil {
		if idx, err := g.SubtreeContracts(ctx, files); err == nil {
			r.SubtreeIdx = idx
		}
	}
}

// strategyClass is Core directives 3's class; Trivial needs line counts, so it is the session's override of Small.
func strategyClass(c PartitionCounts) string {
	switch {
	case c.Directories > partitionDirectLimit || c.Packages >= partitionCrossModule:
		return "large"
	case c.Directories > 1 || c.Files > partitionDirectLimit || c.Packages > 1:
		return "medium"
	}
	return "small"
}

// WithWaves returns r with Waves set to the rounds its chunks take when size run at once.
func (r PartitionResult) WithWaves(size int) PartitionResult {
	if r.Mode == "swarm" {
		r.Waves = (r.Chunks + max(size, 1) - 1) / max(size, 1)
	}
	return r
}

// partitionChunksIndexed is partitionChunks plus first[i], parts[i]'s first chunk index (-1: no chunks).
func partitionChunksIndexed(parts []WorkPartition) (out []WorkPartition, first []int) {
	first = make([]int, len(parts))
	for i, p := range parts {
		cs := partitionSplit(p)
		first[i] = -1
		if len(cs) > 0 {
			first[i] = len(out)
		}
		out = append(out, cs...)
	}
	return out, first
}

// splitEdgesNote explains remapped edges: a split partition's cross-edges are counted per parent, not per chunk.
const splitEdgesNote = "oversized partitions were split into chunks; each one's cross-edges attach to its first chunk"

// remapPartEdges moves edges to each part's first chunk (distinct, so no self-edges); remapped: a split part had one.
func remapPartEdges(edges []codegraph.PartEdge, first []int, total int) (out []codegraph.PartEdge, remapped bool) {
	if total == len(first) && !slices.Contains(first, -1) {
		return edges, false // one chunk per part: indices already match
	}
	span := chunkSpans(first, total)
	for _, e := range edges {
		if e.From < 0 || e.To < 0 || e.From >= len(first) || e.To >= len(first) || first[e.From] < 0 || first[e.To] < 0 {
			continue
		}
		remapped = remapped || span[e.From] > 1 || span[e.To] > 1
		e.From, e.To = first[e.From], first[e.To]
		out = append(out, e)
	}
	return out, remapped
}

// chunkSpans counts each part's chunks from its first index over total chunks.
func chunkSpans(first []int, total int) []int {
	span := make([]int, len(first))
	next := total
	for i := len(first) - 1; i >= 0; i-- {
		if first[i] >= 0 {
			span[i], next = next-first[i], first[i]
		}
	}
	return span
}

// partitionChunks splits each partition over the package limit again at deeper levels, keeping owns disjoint.
func partitionChunks(parts []WorkPartition) []WorkPartition {
	var out []WorkPartition
	for _, p := range parts {
		out = append(out, partitionSplit(p)...)
	}
	return out
}

func partitionSplit(p WorkPartition) []WorkPartition {
	if partitionCounts(p.Owns).Packages <= partitionLargeLimit {
		return []WorkPartition{p}
	}
	var out []WorkPartition
	var pack WorkPartition // sibling subtrees packed greedily in path order; labelled by its first member
	packed := 0
	inherit := func(c WorkPartition) WorkPartition { // chunks keep the parent's wave and hub role
		c.Wave, c.IsHub, c.Callers = p.Wave, p.IsHub, p.Callers
		return c
	}
	flush := func() {
		if pack.FileCount > 0 {
			out = append(out, inherit(pack))
		}
		pack, packed = WorkPartition{}, 0
	}
	for _, g := range partitionAtDepth(p.Root, p.Owns, 1) {
		if g.Root == p.Root && g.FileCount == p.FileCount {
			return []WorkPartition{p} // cannot descend further
		}
		n := partitionCounts(g.Owns).Packages
		if n > partitionLargeLimit { // too big alone: it keeps descending
			flush()
			out = append(out, partitionSplit(inherit(g))...)
			continue
		}
		if packed+n > partitionLargeLimit {
			flush()
		}
		if pack.FileCount == 0 {
			pack.Root = g.Root
		}
		pack.Owns, pack.FileCount, packed = append(pack.Owns, g.Owns...), pack.FileCount+g.FileCount, packed+n
	}
	flush()
	return out
}

// partitionKeep drops what git ignores (.DS_Store) inside a repo, else only OS junk names; real dotfiles stay.
func partitionKeep(root string) func(string) bool {
	set, err := partitionListed(root)
	if err != nil {
		return func(name string) bool { return !slices.Contains([]string{".DS_Store", "Thumbs.db"}, path.Base(name)) }
	}
	return func(name string) bool { return set[name] }
}

// partitionListed is git's non-ignored files under dir; a submodule is one gitlink entry, so its listing is joined in.
func partitionListed(dir string) (map[string]bool, error) {
	listed, err := proc.GitNUL(context.Background(), dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(listed))
	for _, name := range listed {
		if info, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(name))); statErr == nil && info.IsDir() {
			inner, innerErr := partitionListed(filepath.Join(dir, filepath.FromSlash(name)))
			if innerErr != nil {
				return nil, innerErr // the caller falls back to the plain walk for the whole tree
			}
			for n := range inner {
				set[path.Join(name, n)] = true
			}
			continue
		}
		set[name] = true
	}
	return set, nil
}

func partitionFiles(root string, inputs []string) (all, bases, dirs []string, err error) {
	files, keep := map[string]bool{}, partitionKeep(root)
	for _, input := range slices.Sorted(slices.Values(inputs)) {
		if !repoRelative(input) {
			return nil, nil, nil, fmt.Errorf("partition: %q is not a repo-relative path", input)
		}
		rel := path.Clean(filepath.ToSlash(input))
		info, err := partitionInput(root, rel)
		if err != nil {
			return nil, nil, nil, err
		}
		if info == nil {
			continue
		}
		base := rel
		if info.IsDir() {
			dirs = append(dirs, rel)
		} else {
			base = path.Dir(rel)
		}
		bases = append(bases, base)
		named := func(n string) bool { return n == rel || keep(n) } // a file named as an input is always kept
		if err := partitionWalk(os.DirFS(root), rel, files, named); err != nil {
			return nil, nil, nil, fmt.Errorf("partition %q: %w", input, err)
		}
	}
	return slices.Sorted(maps.Keys(files)), bases, dirs, nil
}

// Checking each input component prevents an explicitly named child from traversing a symlink or skipped directory.
func partitionInput(root, rel string) (fs.FileInfo, error) {
	current := root
	var info fs.FileInfo
	for part := range strings.SplitSeq(rel, "/") {
		current = filepath.Join(current, part)
		var err error
		info, err = os.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("partition %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil
		}
		if info.IsDir() && part != "." && partitionSkipDir(part) {
			return nil, nil
		}
	}
	return info, nil
}

var partitionSkippedDirs = map[string]bool{
	"vendor": true, "node_modules": true, "testdata": true, "dist": true, "build": true,
	"venv": true, "third_party": true, "__pycache__": true,
}

func partitionSkipDir(name string) bool {
	return strings.HasPrefix(name, ".") || partitionSkippedDirs[name]
}

func partitionWalk(tree fs.FS, root string, files map[string]bool, keep func(string) bool) error {
	return fs.WalkDir(tree, root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name != "." && partitionSkipDir(entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() && keep(name) {
			files[name] = true
		}
		return nil
	})
}

// sourceExts are recognized code, schema and infra extensions across languages (excluding docs, lockfiles and data).
var sourceExts = map[string]bool{
	".c": true, ".cc": true, ".cpp": true, ".cxx": true, ".h": true, ".hh": true, ".hpp": true,
	".rs": true, ".go": true, ".zig": true, ".lean": true, ".f": true, ".f90": true, ".f95": true, ".f03": true, ".f08": true, ".hs": true,
	".java": true, ".kt": true, ".scala": true, ".cs": true, ".razor": true, ".cshtml": true, ".fs": true, ".vb": true,
	".py": true, ".rb": true, ".php": true, ".lua": true, ".sh": true, ".bash": true, ".ps1": true, ".psm1": true, ".psd1": true,
	".r": true, ".ex": true, ".exs": true,
	".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".swift": true, ".m": true, ".dart": true,
	".sql": true, ".proto": true, ".graphql": true, ".gql": true, ".thrift": true, ".prisma": true,
	".tf": true, ".hcl": true, ".cue": true,
}

// isCodeFile reports a non-test source/schema file across supported languages (outside test-only dirs).
func isCodeFile(file string) bool {
	base := path.Base(file)
	ext := strings.ToLower(path.Ext(base))
	if !sourceExts[ext] || isTestPath(file, base) {
		return false
	}
	return true
}

func isTestPath(file, base string) bool {
	for seg := range strings.SplitSeq(path.Dir(file), "/") {
		if seg == "tests" || seg == "testing" || seg == "testdata" {
			return true
		}
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	return strings.HasPrefix(stem, "test_") || strings.HasSuffix(stem, "_test") ||
		strings.HasSuffix(stem, "Test") || strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec")
}

// Directories and packages count immediate parents of selected files; packages cover any non-test source/schema dir.
func partitionCounts(files []string) PartitionCounts {
	dirs, packages := map[string]bool{}, map[string]bool{}
	for _, file := range files {
		dir := path.Dir(file)
		dirs[dir] = true
		if isCodeFile(file) {
			packages[dir] = true
		}
	}
	return PartitionCounts{Files: len(files), Directories: len(dirs), Packages: len(packages)}
}

func partitionAncestor(nodes []string) string {
	if len(nodes) == 0 {
		return "."
	}
	root := nodes[0]
	for _, node := range nodes[1:] {
		for root != "." && !paths.Within(filepath.FromSlash(node), filepath.FromSlash(root)) {
			root = path.Dir(root)
		}
	}
	return root
}

func partitionRoots(base string, files []string) []WorkPartition {
	immediate := partitionAtDepth(base, files, 1)
	nodes := immediate
	for depth := 2; len(nodes) < partitionMinNodes && depth <= partitionMaxDepth; depth++ {
		nodes = partitionAtDepth(base, files, depth)
	}
	if len(nodes) < partitionMinNodes {
		nodes = immediate
	}
	if len(nodes) <= partitionMaxNodes {
		return nodes
	}
	slices.SortFunc(nodes, func(a, b WorkPartition) int {
		return cmp.Or(cmp.Compare(b.FileCount, a.FileCount), strings.Compare(a.Root, b.Root))
	})
	keep := partitionMaxNodes - 1
	rest := WorkPartition{Root: base}
	for _, node := range nodes[keep:] {
		rest.Owns = append(rest.Owns, node.Owns...)
	}
	slices.Sort(rest.Owns)
	rest.FileCount = len(rest.Owns)
	return append(nodes[:keep:keep], rest)
}

// Files above the requested depth group under their own directory, so descending never drops or splits them.
func partitionAtDepth(base string, files []string, depth int) []WorkPartition {
	groups := map[string][]string{}
	for _, file := range files {
		rel := file
		if base != "." {
			rel = strings.TrimPrefix(file, base+"/")
		}
		parts := strings.Split(rel, "/")
		root := path.Join(base, strings.Join(parts[:min(depth, len(parts)-1)], "/"))
		groups[root] = append(groups[root], file)
	}
	out := make([]WorkPartition, 0, len(groups))
	for _, root := range slices.Sorted(maps.Keys(groups)) {
		out = append(out, WorkPartition{Root: root, FileCount: len(groups[root]), Owns: groups[root]})
	}
	return out
}

func partitionDisjoint(partitions []WorkPartition) error {
	wave := Wave{Number: 1}
	for i, partition := range partitions {
		wave.Tasks = append(wave.Tasks, WaveTask{ID: fmt.Sprintf("Phase 1.%d", i+1), Owns: partition.Owns})
	}
	return waveOverlap(wave)
}

// LeafOwns is each partition's owns, a wholly owned directory at or under a requested one as a single entry.
func (r PartitionResult) LeafOwns() [][]string {
	total := map[string]int{}
	mine := make([]map[string]int, len(r.Partitions))
	for i, p := range r.Partitions {
		mine[i] = map[string]int{}
		for _, file := range p.Owns {
			for d := path.Dir(file); d != "."; d = path.Dir(d) {
				total[d]++
				mine[i][d]++
			}
		}
	}
	out := make([][]string, len(r.Partitions))
	for i, p := range r.Partitions {
		for _, file := range p.Owns {
			own := file
			for d := path.Dir(file); d != "."; d = path.Dir(d) { // the last match is the highest whole directory
				if mine[i][d] == total[d] && r.requested(d) {
					own = d
				}
			}
			// Explicit relativity prevents a bare name inheriting the previous entry's directory.
			if own = "./" + own; !slices.Contains(out[i], own) {
				out[i] = append(out[i], own)
			}
		}
	}
	return out
}

// requested reports whether d is, or lies under, a directory given as an input: files alone never widen to one.
func (r PartitionResult) requested(d string) bool {
	return slices.ContainsFunc(r.dirs, func(in string) bool { return in == "." || d == in || strings.HasPrefix(d, in+"/") })
}

// Render checks the actual wave parser so unusual filenames cannot silently change ownership in a plan.
func (r PartitionResult) Render() (string, error) {
	if r.Mode == "direct" {
		return "Do this work in the current session.\n", nil
	}
	if r.Mode != "swarm" {
		return "", fmt.Errorf("partition: unknown mode %q", r.Mode)
	}
	rendered := r.LeafOwns()
	text := renderPartitionLines(r.Partitions, rendered)
	parsed, err := parseWavesBytes("partition", []byte(text))
	if err != nil {
		return "", fmt.Errorf("partition rendering: %w", err)
	}
	var tasks []WaveTask
	for _, w := range parsed.Waves {
		tasks = append(tasks, w.Tasks...)
	}
	if len(tasks) != len(r.Partitions) {
		return "", errors.New("partition rendering changed the task count")
	}
	for i, task := range tasks {
		if !slices.EqualFunc(task.Owns, rendered[i], func(a, b string) bool { return path.Clean(a) == path.Clean(b) }) {
			return "", fmt.Errorf("partition %q has filenames that cannot be represented as ownership", r.Partitions[i].Root)
		}
	}
	return text, nil
}

func renderPartitionLines(parts []WorkPartition, rendered [][]string) string {
	var out strings.Builder
	ids := PartitionTaskIDs(parts)
	hubIDs := hubTaskIDs(parts, ids)
	for i, p := range parts {
		owns := strings.Join(rendered[i], ", ")
		if len(hubIDs) > 0 && p.Wave == 2 {
			fmt.Fprintf(&out, "- [ ] Phase %s — %s — leaf: claude, Agent: claude — Blocked by: %s — owns: %s\n",
				ids[i], p.Root, strings.Join(hubIDs, ", "), owns)
			continue
		}
		label := p.Root
		if p.IsHub {
			label += " (foundation hub)"
		}
		fmt.Fprintf(&out, "- [ ] Phase %s — %s — leaf: claude, Agent: claude — owns: %s\n", ids[i], label, owns)
	}
	return out.String()
}

// PartitionTaskIDs is each part's task ID for plan and leaves: 2.k for hub-gated downstream, else 1.<index>.
func PartitionTaskIDs(parts []WorkPartition) []string {
	gated := hasHubWaves(parts)
	ids := make([]string, len(parts))
	wave2 := 0
	for i, p := range parts {
		if gated && p.Wave == 2 {
			wave2++
			ids[i] = fmt.Sprintf("2.%d", wave2)
			continue
		}
		ids[i] = fmt.Sprintf("1.%d", i+1)
	}
	return ids
}

// hasHubWaves reports whether parts holds both a Wave-1 hub and a Wave-2 downstream part.
func hasHubWaves(parts []WorkPartition) bool {
	hub := slices.ContainsFunc(parts, func(p WorkPartition) bool { return p.IsHub && p.Wave == 1 })
	return hub && slices.ContainsFunc(parts, func(p WorkPartition) bool { return p.Wave == 2 })
}

// RenderViz renders r as a dependency graph in mermaid, dot, or standalone interactive html.
func (r PartitionResult) RenderViz(title, format string) (string, error) {
	ids := PartitionTaskIDs(r.Partitions)
	gated := hasHubWaves(r.Partitions)
	nodes := make([]codegraph.VizNode, 0, len(r.Partitions))
	for i, p := range r.Partitions {
		dirs := uniqueDirs(p.Owns)
		grp := "Partitions"
		if gated {
			if p.IsHub && p.Wave == 1 {
				grp = "Wave 1 — Foundation Hubs"
			} else {
				grp = "Wave 2 — Downstream"
			}
		}
		sub := fmt.Sprintf("%d dirs · %d files", len(dirs), p.FileCount)
		if p.IntraEdges > 0 {
			sub += fmt.Sprintf(" · %d intra", p.IntraEdges)
		}
		nodes = append(nodes, codegraph.VizNode{
			ID: ids[i], Label: fmt.Sprintf("%s  %s", ids[i], p.Root), Group: grp,
			Subtitle: sub, Wave: p.Wave, IsHub: p.IsHub, Details: dirs, Callers: p.Callers,
		})
	}
	var edges []codegraph.VizEdge
	summary := fmt.Sprintf("%s · %d partitions · %d files · %d packages", r.Mode, len(r.Partitions), r.Counts.Files, r.Counts.Packages)
	if r.Graph != nil {
		summary += fmt.Sprintf(" · intra=%d cross=%d (non-hub cross=%d, hubs=%d)",
			r.Graph.IntraEdges, r.Graph.CrossEdges, r.Graph.NonHubCrossEdges, len(r.Graph.Hubs))
		for _, e := range r.Graph.Edges {
			if e.From >= 0 && e.To >= 0 && e.From < len(ids) && e.To < len(ids) {
				edges = append(edges, codegraph.VizEdge{
					From: ids[e.From], To: ids[e.To], Label: strconv.Itoa(e.Count), Weight: e.Count, IsHub: e.IsHub,
				})
			}
		}
	}
	g := codegraph.VizGraph{Title: cmp.Or(title, "codegraph partition"), Summary: summary, Nodes: nodes, Edges: edges}
	g.Warning = r.graphWarning()
	return codegraph.RenderViz(g, format)
}

func (r PartitionResult) graphWarning() string {
	if r.Graph == nil {
		return ""
	}
	return r.Graph.Warning
}

func uniqueDirs(files []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		d := path.Dir(f)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}

// hubTaskIDs returns the Wave-1 hub task IDs that gate downstream parts, nil when nothing is gated.
func hubTaskIDs(parts []WorkPartition, ids []string) []string {
	if !hasHubWaves(parts) {
		return nil
	}
	var out []string
	for i, p := range parts {
		if p.IsHub && p.Wave == 1 {
			out = append(out, ids[i])
		}
	}
	return out
}
