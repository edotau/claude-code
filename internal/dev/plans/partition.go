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
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/codegraph"
	"github.com/edotau/claude-code/internal/dev/review/planlint"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/routing/inflight"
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
	Root      string   `json:"root"`
	FileCount int      `json:"file_count"`
	Owns      []string `json:"owns"`
}

// GraphMetrics summarizes cross-partition coupling when PartitionGraph splits by codegraph edges.
type GraphMetrics struct {
	IntraEdges       int      `json:"intra_edges"`
	CrossEdges       int      `json:"cross_edges"`
	NonHubIntraEdges int      `json:"non_hub_intra_edges"`
	NonHubCrossEdges int      `json:"non_hub_cross_edges"`
	Hubs             []string `json:"hubs,omitempty"`
	Truncated        bool     `json:"truncated,omitempty"` // the index hit the sync file cap: coupling may be undercounted
	Warning          string   `json:"warning,omitempty"`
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

// Partition treats every regular file as source, including tests and docs, without an extension whitelist.
func Partition(repoRoot string, inputs []string) (PartitionResult, error) {
	return partitionCore(repoRoot, inputs, false)
}

// PartitionGraph splits swarm scopes with the incremental codegraph to minimize cross-partition coupling.
func PartitionGraph(repoRoot string, inputs []string) (PartitionResult, error) {
	return partitionCore(repoRoot, inputs, true)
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
		})
		if err != nil {
			return err
		}
		parts := make([]WorkPartition, 0, len(cut.Parts))
		for _, pt := range cut.Parts {
			parts = append(parts, WorkPartition{Root: pt.Root, FileCount: len(pt.Files), Owns: pt.Files})
		}
		r.Partitions = partitionChunks(parts)
		r.Graph = &GraphMetrics{
			IntraEdges:       cut.IntraEdges,
			CrossEdges:       cut.CrossEdges,
			NonHubIntraEdges: cut.NonHubIntraEdges,
			NonHubCrossEdges: cut.NonHubCrossEdges,
			Hubs:             cut.Hubs,
			Truncated:        r.truncated,
		}
		if r.truncated {
			r.Graph.Warning = truncatedGraphNote
		}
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
	flush := func() {
		if pack.FileCount > 0 {
			out = append(out, pack)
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
			out = append(out, partitionSplit(g)...)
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
	var out strings.Builder
	rendered := r.LeafOwns()
	for i, partition := range r.Partitions {
		fmt.Fprintf(&out, "- [ ] Phase 1.%d — %s — leaf: claude, Agent: claude — owns: %s\n",
			i+1, partition.Root, strings.Join(rendered[i], ", "))
	}
	text := out.String()
	parsed, err := parseWavesBytes("partition", []byte(text))
	if err != nil {
		return "", fmt.Errorf("partition rendering: %w", err)
	}
	if len(parsed.Waves) != 1 || len(parsed.Waves[0].Tasks) != len(r.Partitions) {
		return "", errors.New("partition rendering changed the task count")
	}
	for i, task := range parsed.Waves[0].Tasks {
		if !slices.EqualFunc(task.Owns, rendered[i], func(a, b string) bool { return path.Clean(a) == path.Clean(b) }) {
			return "", fmt.Errorf("partition %q has filenames that cannot be represented as ownership", r.Partitions[i].Root)
		}
	}
	return text, nil
}

// PlanPartition describes dependency Levels and Waves that additionally serialize hot-file lanes.
type PlanPartition struct {
	MachineCeiling int                         `json:"machine_ceiling"`
	Path           string                      `json:"path"`
	Tasks          []WaveTask                  `json:"tasks"`
	Lanes          []PlanLane                  `json:"lanes"`
	Collectors     []PlanCollector             `json:"collectors"`
	Levels         [][]string                  `json:"levels"`
	Waves          [][]string                  `json:"waves"`
	CriticalPath   []string                    `json:"critical_path"`
	Blockers       map[string][]string         `json:"blockers"`
	Held           map[string]string           `json:"held,omitempty"`
	Notes          []string                    `json:"notes,omitempty"`
	ReviewSignal   string                      `json:"review_signal,omitempty"`     // risk signal that raises plan review to cross-family
	Hot            map[string][]string         `json:"hot,omitempty"`               // owned entry -> open task ids sharing it (two or more)
	Indirect       []codegraph.IndirectOverlap `json:"indirect_overlaps,omitempty"` // cross-lane 1-hop blast-radius overlaps from codegraph
}

// PlanLane is a connected component of overlapping owns, including closed tasks for stable lane identity.
type PlanLane struct {
	ID    string   `json:"id"`
	Tasks []string `json:"tasks"`
	Owns  []string `json:"owns"`
	Table []string `json:"table,omitempty"`
}

// PlanCollector joins the lanes contributing to one phase, with one review after the merge.
type PlanCollector struct {
	Phase string   `json:"phase"`
	Lanes []string `json:"lanes"`
}

// PartitionPlan reuses the checklist parser: phase numbers are not waves, and in-context can still name a leaf.
func PartitionPlan(file string) (PlanPartition, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return PlanPartition{}, err
	}
	base := parseBytes(file, raw)
	r := PlanPartition{Path: file, MachineCeiling: inflight.MachineCap(runtime.NumCPU()), Blockers: map[string][]string{}, Held: map[string]string{}}
	if err := r.partitionTasks(base); err != nil {
		return r, err
	}
	if len(r.Tasks) == 0 {
		return r, errors.New("partition: plan has no phase tasks")
	}
	r.partitionLanes(string(raw))
	r.ReviewSignal = r.reviewSignal(base)
	if err := r.partitionLevels(); err != nil {
		return r, err
	}
	r.Waves, _ = r.partitionSchedule(r.partitionLaneIDs())
	return r, nil
}

// PartitionPlanGraph runs PartitionPlan and annotates unblocked cross-lane 1-hop codegraph overlaps.
func PartitionPlanGraph(file, repoRoot string) (PlanPartition, error) {
	r, err := PartitionPlan(file)
	if err != nil || repoRoot == "" {
		return r, err
	}
	// Indirect is optional annotation: a graph that cannot sync or answer leaves a note, not a failed partition.
	ctx := context.Background()
	g, stats, err := openSyncedGraph(ctx, repoRoot, true)
	if err != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("codegraph unavailable: %v", err))
		return r, nil
	}
	defer g.Close()
	if stats.Truncated {
		r.Notes = append(r.Notes, truncatedGraphNote)
	}
	openTasks, blocked := r.openTaskOwns()
	overlaps, err := g.IndirectOverlaps(ctx, openTasks, 1)
	if err != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("codegraph unavailable: %v", err))
		return r, nil
	}
	laneOf := r.partitionLaneIDs()
	for _, ov := range overlaps {
		if laneOf[ov.FromTask] == laneOf[ov.ToTask] || isSerializedByBlocker(blocked, ov.FromTask, ov.ToTask) {
			continue
		}
		r.Indirect = append(r.Indirect, ov)
	}
	return r, nil
}

// openTaskOwns returns the open tasks' owns and their Blocked by lists, keyed by task ID.
func (r PlanPartition) openTaskOwns() ([]codegraph.TaskOwns, map[string][]string) {
	var openTasks []codegraph.TaskOwns
	blocked := map[string][]string{}
	for _, t := range r.Tasks {
		if !t.Done {
			openTasks = append(openTasks, codegraph.TaskOwns{ID: t.ID, Owns: t.Owns})
			blocked[t.ID] = t.BlockedBy
		}
	}
	return openTasks, blocked
}

func isSerializedByBlocker(blocked map[string][]string, a, b string) bool {
	return hasBlockerPath(blocked, a, b) || hasBlockerPath(blocked, b, a)
}

func hasBlockerPath(blocked map[string][]string, task, target string) bool {
	seen := map[string]bool{task: true}
	queue := slices.Clone(blocked[task])
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == target {
			return true
		}
		if seen[cur] {
			continue
		}
		seen[cur] = true
		queue = append(queue, blocked[cur]...)
	}
	return false
}

// reviewSignal reads the open tasks' owns and titles for a risk signal; empty keeps the in-context plan review.
func (r *PlanPartition) reviewSignal(base Plan) string {
	var owns, titles []string
	for _, t := range r.Tasks {
		if !t.Done {
			owns = append(owns, t.Owns...)
		}
	}
	for _, t := range base.Tasks {
		if waveID().MatchString(t.ID) && open(t) {
			titles = append(titles, t.Title)
		}
	}
	return planlint.RiskSignal(owns, strings.Join(titles, "\n"))
}

func (r *PlanPartition) partitionTasks(base Plan) error {
	byID := map[string]Task{}
	for _, t := range base.Tasks {
		id := taskKey(t)
		if id == "" {
			continue
		}
		if _, ok := byID[id]; ok {
			return fmt.Errorf("partition: duplicate task %s", id)
		}
		byID[id] = t
	}
	for _, t := range base.Tasks {
		if !waveID().MatchString(t.ID) {
			continue
		}
		attrs := waveAttributes(t.Title)
		// STATUS and visible lane notes are not ownership. The parser already strips HTML comments.
		owns, _, _ := strings.Cut(attrs["owns"], " — ")
		_, _, entries, _, _, _ := parseTaskText("owns: " + owns)
		id := taskKey(t)
		deps, ok := blockerIDs(attrs["blocked by"], byID)
		if !ok {
			return fmt.Errorf("partition: %s: unresolved Blocked by: %s", id, attrs["blocked by"])
		}
		task := WaveTask{ID: id, Owns: ownEntries(entries, nil), Done: !open(t),
			Leaf: firstWord(attrs["leaf"]), Agent: firstWord(attrs["agent"]), Verify: attrs["verify"],
			Task: "Implement " + id + " from " + r.Path + ". Read its full task block and decisions; keep the original task ID in commit trailers."}
		for _, dep := range deps {
			if !open(byID[dep]) {
				continue
			}
			if !waveID().MatchString(dep) {
				r.Held[id] = "open decision " + dep
				continue
			}
			task.BlockedBy = append(task.BlockedBy, dep)
		}
		task.Manual = partitionManual(task)
		r.Tasks = append(r.Tasks, task)
	}
	slices.SortFunc(r.Tasks, func(a, b WaveTask) int { return partitionIDCompare(a.ID, b.ID) })
	return nil
}

func partitionIDCompare(a, b string) int {
	aa, bb := strings.Split(strings.TrimPrefix(a, "Phase "), "."), strings.Split(strings.TrimPrefix(b, "Phase "), ".")
	for i := 0; i < min(len(aa), len(bb)); i++ {
		x, ex := strconv.Atoi(aa[i])
		y, ey := strconv.Atoi(bb[i])
		if ex == nil && ey == nil && x != y {
			return cmp.Compare(x, y)
		}
		if (ex != nil || ey != nil) && aa[i] != bb[i] {
			return strings.Compare(aa[i], bb[i])
		}
	}
	return cmp.Compare(len(aa), len(bb))
}

// partitionShares is conservative for directory globs: ** owns descendants, not just one path segment.
func partitionShares(a, b []string) bool {
	for _, x := range a {
		if strings.EqualFold(x, "none") {
			continue
		}
		for _, y := range b {
			if strings.EqualFold(y, "none") {
				continue
			}
			if OwnsOverlap(x, y) || OwnsOverlap(partitionGlobRoot(x), partitionGlobRoot(y)) {
				return true
			}
		}
	}
	return false
}

func partitionGlobRoot(p string) string {
	if root, _, ok := strings.Cut(p, "/**"); ok {
		return root
	}
	return p
}

func partitionGroups(tasks []WaveTask) []int {
	groups := make([]int, len(tasks))
	for i := range groups {
		groups[i] = i
	}
	for i, t := range tasks {
		for j := range i {
			if !partitionShares(t.Owns, tasks[j].Owns) {
				continue
			}
			old, group := groups[i], groups[j]
			for k := range groups {
				if groups[k] == old {
					groups[k] = group
				}
			}
		}
	}
	return groups
}

func (r *PlanPartition) partitionLanes(raw string) {
	groups, table := partitionGroups(r.Tasks), partitionLaneTable(raw)
	laneAt := map[int]int{}
	for i, t := range r.Tasks {
		at, ok := laneAt[groups[i]]
		if !ok {
			at = len(r.Lanes)
			laneAt[groups[i]] = at
			r.Lanes = append(r.Lanes, PlanLane{ID: "lane-" + strings.TrimPrefix(t.ID, "Phase ")})
		}
		lane := &r.Lanes[at]
		lane.Tasks = append(lane.Tasks, t.ID)
		lane.Owns = append(lane.Owns, t.Owns...)
		lane.Table = append(lane.Table, table[t.ID]...)
	}
	for i := range r.Lanes {
		lane := &r.Lanes[i]
		slices.Sort(lane.Owns)
		lane.Owns = slices.Compact(lane.Owns)
		slices.Sort(lane.Table)
		lane.Table = slices.Compact(lane.Table)
	}
	r.partitionCollectors()
	r.partitionHot()
	r.Notes = append(r.Notes,
		"Lanes table comparison: rows above name the hand-written lanes intersecting each computed lane. Shared files merge transitively across phases; disjoint tasks split even when the table groups them by purpose. Closed tasks retain lane identity but never dispatch.",
		"Within a lane, Blocked-by dependencies take precedence, then numeric task ID among ready tasks (e.g. D22 can put 2.5 after 2.6). Collectors are per phase, not the table's multi-phase lifecycle collector.")
}

func (r *PlanPartition) partitionHot() {
	owners := map[string][]string{}
	for _, t := range r.Tasks {
		if t.Done {
			continue
		}
		for _, own := range t.Owns {
			if strings.EqualFold(own, "none") {
				continue
			}
			own = filepath.Clean(own)
			if !slices.Contains(owners[own], t.ID) {
				owners[own] = append(owners[own], t.ID)
			}
		}
	}
	for file, ids := range owners {
		if len(ids) < 2 {
			continue
		}
		if r.Hot == nil {
			r.Hot = map[string][]string{}
		}
		r.Hot[file] = ids
	}
}

func (r *PlanPartition) partitionCollectors() {
	collectors := map[string][]string{}
	laneOf := r.partitionLaneIDs()
	for _, t := range r.Tasks {
		phase, _, _ := strings.Cut(t.ID, ".")
		if !slices.Contains(collectors[phase], laneOf[t.ID]) {
			collectors[phase] = append(collectors[phase], laneOf[t.ID])
		}
	}
	for _, phase := range slices.SortedFunc(maps.Keys(collectors), partitionIDCompare) {
		r.Collectors = append(r.Collectors, PlanCollector{Phase: phase, Lanes: collectors[phase]})
	}
}

func (r *PlanPartition) partitionLaneIDs() map[string]string {
	out := map[string]string{}
	for _, lane := range r.Lanes {
		for _, id := range lane.Tasks {
			out[id] = lane.ID
		}
	}
	return out
}

func partitionLaneTable(raw string) map[string][]string {
	out := map[string][]string{}
	in := false
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = strings.TrimSpace(line) == "## Lanes"
		}
		if !in || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := tableCells(line)
		if len(cells) < 2 {
			continue
		}
		ids, err := tablePackages(cells[1])
		if err != nil {
			continue
		}
		for id := range ids {
			out[id] = append(out[id], strings.ReplaceAll(cells[0], "`", ""))
		}
	}
	return out
}

// partitionLevels validates the dependency DAG, then computes levels and their longest-path witness.
func (r *PlanPartition) partitionLevels() error {
	all := map[string]WaveTask{}
	for _, t := range r.Tasks {
		all[t.ID] = t
	}
	state := map[string]int{}
	for _, t := range r.Tasks {
		if cycle := blockerCycle(t.ID, all, state, nil); cycle != nil {
			return fmt.Errorf("partition: dependency cycle: %s", strings.Join(cycle, " -> "))
		}
	}
	var done map[string]bool
	r.Levels, done = r.partitionSchedule(nil)
	r.partitionCritical(all)
	r.partitionBlockers(done)
	return nil
}

func (r *PlanPartition) partitionCritical(all map[string]WaveTask) {
	chains := map[string][]string{}
	for _, level := range r.Levels {
		for _, id := range level {
			var chain []string
			for _, dep := range all[id].BlockedBy {
				if len(chains[dep]) > len(chain) {
					chain = chains[dep]
				}
			}
			chains[id] = append(slices.Clone(chain), id)
			if len(chains[id]) > len(r.CriticalPath) {
				r.CriticalPath = chains[id]
			}
		}
	}
}

func (r *PlanPartition) partitionBlockers(done map[string]bool) {
	for _, t := range r.Tasks {
		if t.Done {
			continue
		}
		if !done[t.ID] && r.Held[t.ID] == "" {
			r.Held[t.ID] = "depends on a held task"
		}
		for _, dep := range t.BlockedBy {
			r.Blockers[dep] = append(r.Blockers[dep], t.ID)
		}
	}
	for id, children := range r.Blockers {
		if len(children) < 2 {
			delete(r.Blockers, id)
		}
	}
}

func partitionDepsDone(t WaveTask, done map[string]bool) bool {
	return !slices.ContainsFunc(t.BlockedBy, func(id string) bool { return !done[id] })
}

func (r *PlanPartition) partitionEligible(t WaveTask, done map[string]bool) bool {
	return !t.Done && !done[t.ID] && r.Held[t.ID] == "" && partitionDepsDone(t, done)
}

// partitionSchedule is Kahn's algorithm; a nil lane map computes the dependency graph without ownership edges.
func (r *PlanPartition) partitionSchedule(laneOf map[string]string) ([][]string, map[string]bool) {
	var waves [][]string
	done := map[string]bool{}
	for {
		var wave []string
		busy := map[string]bool{}
		for _, t := range r.Tasks {
			lane := cmp.Or(laneOf[t.ID], t.ID)
			if busy[lane] || !r.partitionEligible(t, done) {
				continue
			}
			wave = append(wave, t.ID)
			busy[lane] = true
		}
		if len(wave) == 0 {
			return waves, done
		}
		waves = append(waves, wave)
		for _, id := range wave {
			done[id] = true
		}
	}
}

// partitionExternalOwn cannot be expressed as a repository-relative waves ownership claim.
func partitionExternalOwn(own string) bool {
	return filepath.IsAbs(own) || strings.HasPrefix(own, "~/") || strings.HasPrefix(own, "../")
}

func partitionManual(t WaveTask) bool {
	return t.Leaf == "main" || slices.ContainsFunc(t.Owns, partitionExternalOwn)
}
