package plans

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	partitionDirectLimit = 5  // Small expanded scopes do not need a separate leaf.
	partitionMinNodes    = 3  // Descend until there is enough independent work to fan out.
	partitionMaxNodes    = 5  // Bound orchestration overhead by combining the smaller roots.
	partitionMaxDepth    = 3  // Avoid fragmenting a deep tree indefinitely.
	partitionLargeLimit  = 15 // Let the caller ask the owner before a broad package fan-out.
)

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

// PartitionResult is deterministic for an unchanged filesystem; Large never blocks partitioning.
type PartitionResult struct {
	Mode       string          `json:"mode"`
	Counts     PartitionCounts `json:"counts"`
	Large      bool            `json:"large"`
	Chunks     int             `json:"chunks"` // partitions of a swarm: each covers at most partitionLargeLimit packages
	Waves      int             `json:"waves"`  // dispatch rounds of Chunks at the caller's slot size, set by WithWaves
	Partitions []WorkPartition `json:"partitions"`
	dirs       []string        // directories named as inputs: only these may render as a whole-directory own
}

// Partition treats every regular file as source, including tests and docs, without an extension whitelist.
func Partition(repoRoot string, inputs []string) (PartitionResult, error) {
	result := PartitionResult{Mode: "direct", Partitions: []WorkPartition{}}
	if len(inputs) == 0 {
		return result, errors.New("partition: supply at least one repo-relative path")
	}
	root, err := os.Lstat(repoRoot)
	if err != nil {
		return result, fmt.Errorf("partition root: %w", err)
	}
	if !root.IsDir() {
		return result, fmt.Errorf("partition root %q is not a directory (symlinks are not followed)", repoRoot)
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
	base := partitionAncestor(bases)
	result.Partitions = []WorkPartition{{Root: base, FileCount: len(files), Owns: files}}
	// One directory is one leaf-sized task however many files it holds: parallel writers in a package collide.
	if result.Counts.Directories > 1 && (result.Counts.Files > partitionDirectLimit || result.Counts.Packages > 1) {
		result.Mode = "swarm"
		result.Partitions = partitionRoots(base, files)
		result.Partitions = partitionChunks(result.Partitions)
		result.Chunks = len(result.Partitions)
	}
	return result, partitionDisjoint(result.Partitions)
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

func partitionSkipDir(name string) bool {
	return strings.HasPrefix(name, ".") || slices.Contains([]string{"vendor", "node_modules", "testdata"}, name)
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

// Directories and packages count immediate parents of selected files, not empty or intermediate directories.
func partitionCounts(files []string) PartitionCounts {
	dirs, packages := map[string]bool{}, map[string]bool{}
	for _, file := range files {
		dir := path.Dir(file)
		dirs[dir] = true
		if strings.HasSuffix(file, ".go") && !strings.HasSuffix(file, "_test.go") {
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
