package pack

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// PartitionStrategy is "direct" (<=5 pruned dirs) or "swarm" (>5 pruned dirs, Adaptive Depth Partitioning).
type PartitionStrategy string

const (
	StrategyDirect PartitionStrategy = "direct"
	StrategySwarm  PartitionStrategy = "swarm"

	DefaultTargetChunkLines = 1500
	DefaultMaxWorkers       = 5
	directDirThreshold      = 5
	maxAdaptiveDepth        = 3
)

// PartitionOptions configures BuildPartitionPlan; zero fields use defaults.
type PartitionOptions struct {
	TargetLines int
	MaxWorkers  int
}

// PartitionPlan is the deterministic, zero-LLM subtree plan produced by BuildPartitionPlan.
type PartitionPlan struct {
	Version     int               `json:"version"`
	ID          string            `json:"id"`
	Root        string            `json:"root"`
	Strategy    PartitionStrategy `json:"strategy"`
	PrunedDirs  int               `json:"pruned_dirs"`
	Depth       int               `json:"depth"`
	Workers     int               `json:"workers"`
	TargetLines int               `json:"target_lines"`
	Partitions  []Partition       `json:"partitions"`
}

// Partition is one worker's exact file set, roots, and post-order declaration-safe code chunks.
type Partition struct {
	ID          string      `json:"id"`
	Roots       []string    `json:"roots"`
	Files       []string    `json:"files"`
	Fallback    bool        `json:"fallback,omitempty"`
	SourceLines int         `json:"source_lines"`
	Chunks      []CodeChunk `json:"chunks"`
}

// CodeChunk is one ~1,500-line declaration-safe chunk with full file imports and top-level symbols.
type CodeChunk struct {
	ID       string         `json:"id"`
	Order    int            `json:"order"`
	Lines    int            `json:"lines"`
	Oversize bool           `json:"oversize,omitempty"`
	Spans    []FileSpan     `json:"spans"`
	Files    []FileMetadata `json:"files"`
}

// FileSpan is an inclusive 1-based line range within a repo-relative file.
type FileSpan struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// FileMetadata holds complete imports and top-level symbols for one file contributing to a chunk.
type FileMetadata struct {
	Path     string      `json:"path"`
	Language string      `json:"language"`
	SHA256   string      `json:"sha256"`
	Imports  []ImportRef `json:"imports,omitempty"`
	Symbols  []SymbolRef `json:"symbols,omitempty"`
}

// ImportRef is one file import entry.
type ImportRef struct {
	Path  string `json:"path"`
	Alias string `json:"alias,omitempty"`
}

// SymbolRef is one top-level declaration in a file.
type SymbolRef struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Receiver  string `json:"receiver,omitempty"`
	Exported  bool   `json:"exported"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

type bfsDir struct {
	rel     string
	depth   int
	parent  string
	files   []discFile
	hasCode bool
}

type discFile struct {
	rel    string
	dir    string
	lines  int
	isCode bool
	isCfg  bool
}

var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, ".antigravity": true, ".idea": true, ".vscode": true,
	"node_modules": true, "vendor": true, "venv": true, ".venv": true, "__pycache__": true,
	"dist": true, "build": true, "target": true, "third_party": true, "coverage": true,
	"testdata": true, "__tests__": true, "state": true,
}

// BuildPartitionPlan discovers non-test source files via sorted FIFO BFS, prunes bottom-up, and partitions adaptively.
func BuildPartitionPlan(ctx context.Context, root string, inputs []string, opts PartitionOptions) (PartitionPlan, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return PartitionPlan{}, err
	}
	target := cmp.Or(opts.TargetLines, DefaultTargetChunkLines)
	maxW := min(cmp.Or(opts.MaxWorkers, DefaultMaxWorkers), DefaultMaxWorkers)
	dirs, err := discoverBFS(ctx, absRoot, normalizeInputs(inputs))
	if err != nil {
		return PartitionPlan{}, err
	}
	pruned := pruneBottomUp(dirs)
	files := collectPrunedFiles(pruned)
	strategy := StrategyDirect
	depth := 0
	var parts []Partition
	if len(pruned) <= directDirThreshold {
		parts = []Partition{buildOnePartition(absRoot, "p1", []string{rootLabel(inputs)}, files, false, target)}
	} else {
		strategy = StrategySwarm
		depth, parts = adaptivePartition(absRoot, pruned, files, maxW, target)
	}
	plan := PartitionPlan{
		Version: 1, Root: filepath.ToSlash(absRoot), Strategy: strategy,
		PrunedDirs: len(pruned), Depth: depth, Workers: len(parts),
		TargetLines: target, Partitions: parts,
	}
	plan.ID = partitionPlanID(plan)
	return plan, nil
}

func normalizeInputs(inputs []string) []string {
	if len(inputs) == 0 {
		return []string{"."}
	}
	seen := map[string]bool{}
	var out []string
	for _, in := range inputs {
		c := path.Clean(filepath.ToSlash(strings.TrimSpace(in)))
		if c == "" {
			c = "."
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

func rootLabel(inputs []string) string {
	norm := normalizeInputs(inputs)
	return norm[0]
}

type bfsItem struct {
	rel, parent string
	depth       int
	rules       []ignoreRule
}

// discoverBFS walks inputs level-by-level via FIFO queue, skipping symlinks and .gitignore/.egmignore matches.
func discoverBFS(ctx context.Context, absRoot string, inputs []string) ([]*bfsDir, error) {
	queue := seedBFSQueue(absRoot, inputs)
	var visited []*bfsDir
	seen := map[string]bool{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]
		if seen[cur.rel] {
			continue
		}
		seen[cur.rel] = true
		node, next := scanBFSDir(absRoot, cur)
		visited = append(visited, node)
		queue = append(queue, next...)
	}
	return visited, nil
}

func seedBFSQueue(absRoot string, inputs []string) []bfsItem {
	baseRules := loadIgnoreRules(absRoot, ".")
	var queue []bfsItem
	for _, in := range inputs {
		abs := absRoot
		if in != "." {
			abs = filepath.Join(absRoot, filepath.FromSlash(in))
		}
		if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			queue = append(queue, bfsItem{rel: in, depth: 0, rules: baseRules})
		}
	}
	return queue
}

func scanBFSDir(absRoot string, cur bfsItem) (*bfsDir, []bfsItem) {
	abs, rules := bfsDirScope(absRoot, cur)
	node := &bfsDir{rel: cur.rel, depth: cur.depth, parent: cur.parent}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return node, nil
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	var next []bfsItem
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		childRel := joinRel(cur.rel, e.Name())
		if e.IsDir() {
			if !shouldSkipDir(e.Name()) && !matchesIgnoreRules(rules, childRel, true) {
				next = append(next, bfsItem{rel: childRel, parent: cur.rel, depth: cur.depth + 1, rules: rules})
			}
			continue
		}
		if f, ok := inspectDiscFile(absRoot, cur.rel, childRel, rules); ok {
			node.files = append(node.files, f)
			node.hasCode = node.hasCode || f.isCode
		}
	}
	return node, next
}

func bfsDirScope(absRoot string, cur bfsItem) (string, []ignoreRule) {
	if cur.rel == "." {
		return absRoot, cur.rules
	}
	return filepath.Join(absRoot, filepath.FromSlash(cur.rel)),
		append(slices.Clone(cur.rules), loadIgnoreRules(absRoot, cur.rel)...)
}

func joinRel(parent, name string) string {
	if parent == "." {
		return name
	}
	return path.Join(parent, name)
}

func shouldSkipDir(name string) bool {
	return strings.HasPrefix(name, ".") || skipDirs[name] || secretDirs[name]
}

func skipDiscFile(rel, base, ext string, rules []ignoreRule) bool {
	if IsTestPath(rel) || binaryExtensions[ext] || secretExtensions[ext] || secretNames[strings.ToLower(base)] {
		return true
	}
	return ext == ".css" || ext == ".scss" || strings.HasPrefix(base, ".env") || matchesIgnoreRules(rules, rel, false)
}

func inspectDiscFile(absRoot, dirRel, rel string, rules []ignoreRule) (discFile, bool) {
	base := path.Base(rel)
	ext := strings.ToLower(path.Ext(base))
	if skipDiscFile(rel, base, ext, rules) {
		return discFile{}, false
	}
	b, err := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(rel)))
	if err != nil || bytesHasNUL(b) {
		return discFile{}, false
	}
	isCfg := isConfigFile(base, ext)
	isCode := !isCfg && isSourceOrContract(base, ext)
	if !isCode && !isCfg {
		return discFile{}, false
	}
	return discFile{rel: rel, dir: dirRel, lines: countLines(b), isCode: isCode, isCfg: isCfg}, true
}

func pruneBottomUp(dirs []*bfsDir) []*bfsDir {
	keep := make(map[string]bool, len(dirs))
	for _, d := range slices.Backward(dirs) {
		if d.hasCode || keep[d.rel] {
			keep[d.rel] = true
			if d.parent != "" {
				keep[d.parent] = true
			}
		}
	}
	var out []*bfsDir
	for _, d := range dirs {
		if keep[d.rel] {
			d.files = filterDirConfigs(d.files, d.hasCode)
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return keepConfigOnlyDirs(dirs)
	}
	return out
}

func keepConfigOnlyDirs(dirs []*bfsDir) []*bfsDir {
	var out []*bfsDir
	for _, d := range dirs {
		d.files = filterDirConfigs(d.files, false)
		if len(d.files) > 0 {
			out = append(out, d)
		}
	}
	return out
}

func filterDirConfigs(files []discFile, hasCode bool) []discFile {
	capLines := 800
	if hasCode {
		capLines = 200
	}
	var out []discFile
	for _, f := range files {
		if f.isCfg && f.lines > capLines {
			continue
		}
		out = append(out, f)
	}
	return out
}

func collectPrunedFiles(dirs []*bfsDir) []discFile {
	var out []discFile
	for _, d := range dirs {
		out = append(out, d.files...)
	}
	return out
}

type depthGroup struct {
	root  string
	files []discFile
	lines int
}

// adaptivePartition runs Adaptive Depth Partitioning (depth 1..3, 3-5 groups, >5 folds tail into 1 fallback).
func adaptivePartition(absRoot string, dirs []*bfsDir, files []discFile, maxW, target int) (int, []Partition) {
	chosenDepth := 1
	var groups map[string][]discFile
	for d := 1; d <= maxAdaptiveDepth; d++ {
		chosenDepth = d
		groups = groupByDepth(files, d)
		if len(groups) >= 3 || d == maxAdaptiveDepth {
			break
		}
	}
	list := sortedDepthGroups(groups)
	if len(list) <= maxW {
		slices.SortFunc(list, func(a, b depthGroup) int { return strings.Compare(a.root, b.root) })
		out := make([]Partition, 0, len(list))
		for i, g := range list {
			out = append(out, buildOnePartition(absRoot, fmt.Sprintf("p%d", i+1), []string{g.root}, g.files, false, target))
		}
		return chosenDepth, out
	}
	return chosenDepth, foldFallbackGroups(absRoot, list, maxW, target)
}

func sortedDepthGroups(groups map[string][]discFile) []depthGroup {
	list := make([]depthGroup, 0, len(groups))
	for r, fs := range groups {
		total := 0
		for _, f := range fs {
			total += f.lines
		}
		list = append(list, depthGroup{root: r, files: fs, lines: total})
	}
	slices.SortFunc(list, func(a, b depthGroup) int {
		if a.lines != b.lines {
			return b.lines - a.lines
		}
		return strings.Compare(a.root, b.root)
	})
	return list
}

func foldFallbackGroups(absRoot string, list []depthGroup, maxW, target int) []Partition {
	head := slices.Clone(list[:maxW-1])
	tail := list[maxW-1:]
	slices.SortFunc(head, func(a, b depthGroup) int { return strings.Compare(a.root, b.root) })
	out := make([]Partition, 0, maxW)
	for i, g := range head {
		out = append(out, buildOnePartition(absRoot, fmt.Sprintf("p%d", i+1), []string{g.root}, g.files, false, target))
	}
	var fbRoots []string
	var fbFiles []discFile
	for _, g := range tail {
		fbRoots = append(fbRoots, g.root)
		fbFiles = append(fbFiles, g.files...)
	}
	slices.Sort(fbRoots)
	return append(out, buildOnePartition(absRoot, fmt.Sprintf("p%d", len(out)+1), fbRoots, fbFiles, true, target))
}

func groupByDepth(files []discFile, depth int) map[string][]discFile {
	groups := map[string][]discFile{}
	for _, f := range files {
		key := depthPrefix(f.dir, depth)
		groups[key] = append(groups[key], f)
	}
	return groups
}

func depthPrefix(dir string, depth int) string {
	clean := path.Clean(filepath.ToSlash(strings.TrimPrefix(dir, "./")))
	if clean == "." || clean == "" || depth <= 0 {
		return "."
	}
	segs := strings.Split(clean, "/")
	if len(segs) <= depth {
		return clean
	}
	return strings.Join(segs[:depth], "/")
}

func buildOnePartition(absRoot, id string, roots []string, files []discFile, fallback bool, target int) Partition {
	paths := make([]string, 0, len(files))
	lines := 0
	for _, f := range files {
		paths = append(paths, f.rel)
		lines += f.lines
	}
	slices.Sort(paths)
	return Partition{
		ID: id, Roots: roots, Files: paths, Fallback: fallback,
		SourceLines: lines, Chunks: chunkPartition(absRoot, id, files, target),
	}
}

func partitionPlanID(p PartitionPlan) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s:%s:%d:%d", p.Root, p.Strategy, p.PrunedDirs, p.TargetLines)
	for _, part := range p.Partitions {
		fmt.Fprintf(h, "|%s:%s:%d", part.ID, strings.Join(part.Roots, ","), len(part.Files))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

type ignoreRule struct {
	base    string
	pattern string
	negate  bool
	dirOnly bool
}

func loadIgnoreRules(absRoot, dirRel string) []ignoreRule {
	var out []ignoreRule
	dirAbs := absRoot
	if dirRel != "." {
		dirAbs = filepath.Join(absRoot, filepath.FromSlash(dirRel))
	}
	for _, name := range []string{".gitignore", ".egmignore"} {
		b, err := os.ReadFile(filepath.Join(dirAbs, name))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			r := ignoreRule{base: dirRel}
			if rest, ok := strings.CutPrefix(line, "!"); ok {
				r.negate, line = true, rest
			}
			if rest, ok := strings.CutSuffix(line, "/"); ok {
				r.dirOnly, line = true, rest
			}
			r.pattern = strings.TrimPrefix(line, "/")
			if r.pattern != "" {
				out = append(out, r)
			}
		}
	}
	return out
}

func matchesIgnoreRules(rules []ignoreRule, rel string, isDir bool) bool {
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		target := rel
		if r.base != "." {
			rest, ok := strings.CutPrefix(rel, r.base+"/")
			if !ok {
				continue
			}
			target = rest
		}
		if matchIgnore(r.pattern, target) {
			ignored = !r.negate
		}
	}
	return ignored
}

func matchIgnore(pat, rel string) bool {
	if strings.Contains(pat, "/") {
		ok, _ := path.Match(pat, rel)
		return ok || strings.HasPrefix(rel, strings.TrimSuffix(pat, "/**")+"/")
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if ok, _ := path.Match(pat, seg); ok {
			return true
		}
	}
	return false
}
