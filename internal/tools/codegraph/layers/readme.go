package layers

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Markers around the generated README structure section; the begin marker carries the two hashes.
const (
	StructureBeginPrefix = "<!-- graph:structure:begin "
	StructureEnd         = "<!-- graph:structure:end -->"
)

// ReadmeDiff is what differs between the README block and a fresh render.
type ReadmeDiff struct {
	Equal   bool
	Added   []string
	Removed []string
	Changed []string
}

type treeDir struct {
	dir   string
	about string
	built bool
}

type treePattern struct {
	glob  string
	built bool
	dirs  []treeDir
}

type treeLayer struct {
	layer    graph.Layer
	patterns []treePattern
}

var (
	beginRe = textx.LazyRegexp(`rules=(\S+) tree=(\S+) -->`)
	layerRe = textx.LazyRegexp(`^(\S+)  rank (\d+)  (.*)$`)
	dirRe   = textx.LazyRegexp(`^\[( |x)\] (\S+)(?:  (.*))?$`)
	edgeRe  = textx.LazyRegexp(`^\s*(\S+) (?:-->|-\.->)\|([^|]*)\| (\S+)$`)
	nodeRe  = textx.LazyRegexp(`[^A-Za-z0-9_]`)
)

// normalizeDirs cleans, de-duplicates and sorts directories so every hash and render sees one canonical list.
func normalizeDirs(dirs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		n := normalizePath(d)
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// TreeHash is 12 hex of sha256 over the sorted, de-duplicated built directories joined by newlines.
func TreeHash(builtDirs []string) string {
	return fsx.SHA256Bytes([]byte(strings.Join(normalizeDirs(builtDirs), "\n")))[:12]
}

// RenderStructure renders the whole marker-delimited block; the same inputs always give the same bytes.
func RenderStructure(rules graph.Rules, builtDirs []string, v graph.View) string {
	layers, unassigned := buildTree(rules, builtDirs)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%srules=%s tree=%s -->\n\n", StructureBeginPrefix, rules.Hash, TreeHash(builtDirs))
	sb.WriteString("```text\n")
	writeTree(&sb, layers, unassigned)
	sb.WriteString("```\n\n```mermaid\n")
	sb.WriteString(structureMermaid(layers, v))
	sb.WriteString("```\n\n") // blank lines around the fences keep the block Markdown-lint clean
	sb.WriteString(StructureEnd)
	return sb.String()
}

// buildTree places each sub row under its first matching glob, then adds built directories that no sub row names.
func buildTree(rules graph.Rules, builtDirs []string) ([]treeLayer, []string) {
	built := map[string]bool{}
	dirs := normalizeDirs(builtDirs)
	for _, d := range dirs {
		built[d] = true
	}
	layers := make([]treeLayer, len(rules.Layers))
	listed := map[string]bool{}
	for i, layer := range rules.Layers {
		layers[i] = treeLayer{layer: layer, patterns: make([]treePattern, len(layer.Dirs))}
		for j, glob := range layer.Dirs {
			layers[i].patterns[j].glob = normalizePath(glob)
		}
		for _, sub := range layer.Sub {
			dir := normalizePath(sub.Dir)
			p := &layers[i].patterns[patternIndex(layer.Dirs, dir)]
			p.dirs = append(p.dirs, treeDir{dir: dir, about: sub.About, built: built[dir]})
			listed[string(layer.Name)+"\n"+dir] = true
		}
	}
	var unassigned []string
	for _, d := range dirs {
		if !placeBuilt(rules, layers, listed, d) && !IsIgnored(rules, d) {
			unassigned = append(unassigned, d)
		}
	}
	return layers, unassigned
}

// placeBuilt marks the glob that claims dir as built and lists dir under it when no sub row did.
func placeBuilt(rules graph.Rules, layers []treeLayer, listed map[string]bool, dir string) bool {
	asg, ok := Assign(rules, dir)
	if !ok {
		return false
	}
	for i := range layers {
		if layers[i].layer.Name != asg.Layer.Name {
			continue
		}
		p := &layers[i].patterns[patternIndex(asg.Layer.Dirs, dir)]
		p.built = true
		if !listed[string(asg.Layer.Name)+"\n"+dir] {
			p.dirs = append(p.dirs, treeDir{dir: dir, built: true})
		}
		return true
	}
	return false
}

// patternIndex is the first glob matching dir, or 0 so a sub row outside every glob still renders.
func patternIndex(globs []string, dir string) int {
	for i, g := range globs {
		if MatchGlob(g, dir) {
			return i
		}
	}
	return 0
}

func branch(last bool) (string, string) {
	if last {
		return "└── ", "    "
	}
	return "├── ", "│   "
}

func checkbox(built bool) string {
	if built {
		return "[x]"
	}
	return "[ ]"
}

func writeTree(sb *strings.Builder, layers []treeLayer, unassigned []string) {
	sb.WriteString("layers.toml (lowest rank first; [x] = holds code)\n")
	for i, tl := range layers {
		head, indent := branch(i == len(layers)-1 && len(unassigned) == 0)
		fmt.Fprintf(sb, "%s%s  rank %d  %s\n", head, tl.layer.Name, tl.layer.Rank, tl.layer.About)
		for j, p := range tl.patterns {
			phead, pindent := branch(j == len(tl.patterns)-1)
			fmt.Fprintf(sb, "%s%s%s %s\n", indent, phead, checkbox(p.built), p.glob)
			writeDirs(sb, indent+pindent, p.dirs)
		}
	}
	if len(unassigned) == 0 {
		return
	}
	sb.WriteString("└── " + unassignedGroup + "  rank -  directories with code that no layer claims\n")
	for i, d := range unassigned {
		head, _ := branch(i == len(unassigned)-1)
		fmt.Fprintf(sb, "    %s%s %s/\n", head, checkbox(true), d)
	}
}

func writeDirs(sb *strings.Builder, prefix string, dirs []treeDir) {
	for k, d := range dirs {
		head, _ := branch(k == len(dirs)-1)
		line := fmt.Sprintf("%s%s%s %s/", prefix, head, checkbox(d.built), d.dir)
		if d.about != "" {
			line += "  " + d.about
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}
}

// mermaidID prefixes and sanitizes a layer name so it can never collide with a Mermaid keyword such as "end".
func mermaidID(name graph.LayerName) string {
	return "L_" + nodeRe().ReplaceAllString(string(name), "_")
}

// structureMermaid lists layers highest rank first, then the view's real edges between layers.
func structureMermaid(layers []treeLayer, v graph.View) string {
	var sb strings.Builder
	sb.WriteString("flowchart TB\n")
	ids := map[string]string{}
	builtGroups := map[string]bool{}
	for _, g := range v.Groups {
		builtGroups[g.Name] = g.Built
	}
	for _, tl := range slices.Backward(layers) {
		name := string(tl.layer.Name)
		ids[name] = mermaidID(tl.layer.Name)
		label := fmt.Sprintf("%d %s", tl.layer.Rank, name)
		if builtGroups[name] || layerBuilt(tl) {
			label += " " + builtMark
		}
		label = mermaidText(label) + "<br/>" + mermaidText(layerBases(tl))
		fmt.Fprintf(&sb, "  %s[\"%s\"]\n", ids[name], label)
	}
	var red []int
	link := 0
	for _, e := range v.Edges {
		from, fromOK := ids[e.From]
		to, toOK := ids[e.To]
		if !fromOK || !toOK {
			continue
		}
		sb.WriteString(mermaidEdge(from, to, e))
		sb.WriteString("\n")
		if e.Violation != "" {
			red = append(red, link)
		}
		link++
	}
	sb.WriteString(linkStyles(red))
	return sb.String()
}

func layerBuilt(tl treeLayer) bool {
	for _, p := range tl.patterns {
		if p.built {
			return true
		}
	}
	return false
}

func layerBases(tl treeLayer) string {
	bases := make([]string, len(tl.patterns))
	for i, p := range tl.patterns {
		bases[i] = strings.TrimSuffix(strings.TrimSuffix(p.glob, "/**"), "/*")
	}
	return strings.Join(bases, " · ")
}

// findBlock returns the byte span from the begin marker through the end marker.
func findBlock(text string) (int, int, error) {
	begin := strings.Index(text, StructureBeginPrefix)
	if begin < 0 {
		return 0, 0, errors.New("README has no structure begin marker")
	}
	end := strings.Index(text[begin:], StructureEnd)
	if end < 0 {
		return 0, 0, errors.New("README has no structure end marker after the begin marker")
	}
	return begin, begin + end + len(StructureEnd), nil
}

// WriteReadme swaps the marker-delimited block for rendered, writing atomically and only when bytes change.
func WriteReadme(readmePath string, rendered string) (bool, error) {
	data, err := os.ReadFile(readmePath)
	if err != nil {
		return false, fmt.Errorf("read %q: %w", readmePath, err)
	}
	info, err := os.Stat(readmePath)
	if err != nil {
		return false, fmt.Errorf("stat %q: %w", readmePath, err)
	}
	text := string(data)
	begin, end, err := findBlock(text)
	if err != nil {
		return false, fmt.Errorf("%s: %w", readmePath, err)
	}
	updated := text[:begin] + strings.TrimRight(rendered, "\n") + text[end:]
	if updated == text {
		return false, nil
	}
	if err := fsx.WriteAtomic(readmePath, []byte(updated), info.Mode().Perm()); err != nil {
		return false, err
	}
	return true, nil
}

// structureFacts is the comparable content of a rendered block.
type structureFacts struct {
	rulesHash, treeHash string
	layers              map[string]string
	dirs                map[string]treeDir
	edges               map[string]string
}

func parseStructure(block string) structureFacts {
	f := structureFacts{layers: map[string]string{}, dirs: map[string]treeDir{}, edges: map[string]string{}}
	for raw := range strings.SplitSeq(block, "\n") {
		if m := beginRe().FindStringSubmatch(raw); m != nil && strings.HasPrefix(raw, StructureBeginPrefix) {
			f.rulesHash, f.treeHash = m[1], m[2]
			continue
		}
		if m := edgeRe().FindStringSubmatch(raw); m != nil {
			f.edges[m[1]+" -> "+m[3]] = m[2]
			continue
		}
		line := strings.TrimLeft(raw, "│├└─ ")
		if m := layerRe().FindStringSubmatch(line); m != nil {
			f.layers[m[1]] = "rank " + m[2] + ", " + m[3]
			continue
		}
		if m := dirRe().FindStringSubmatch(line); m != nil {
			dir := strings.TrimSuffix(m[2], "/")
			f.dirs[dir] = treeDir{dir: dir, about: m[3], built: m[1] == "x"}
		}
	}
	return f
}

// CheckReadme compares the README block with a fresh render and groups the differences as added, removed, changed.
func CheckReadme(readmePath string, rules graph.Rules, builtDirs []string, v graph.View) (ReadmeDiff, error) {
	data, err := os.ReadFile(readmePath)
	if err != nil {
		return ReadmeDiff{}, fmt.Errorf("read %q: %w", readmePath, err)
	}
	begin, end, err := findBlock(string(data))
	if err != nil {
		return ReadmeDiff{}, fmt.Errorf("%s: %w", readmePath, err)
	}
	current := string(data)[begin:end]
	fresh := RenderStructure(rules, builtDirs, v)
	if current == fresh {
		return ReadmeDiff{Equal: true}, nil
	}
	diff := diffFacts(parseStructure(current), parseStructure(fresh))
	if len(diff.Added)+len(diff.Removed)+len(diff.Changed) == 0 {
		diff.Changed = append(diff.Changed, "structure block text differs from a fresh render")
	}
	return diff, nil
}

func diffFacts(old, fresh structureFacts) ReadmeDiff {
	var d ReadmeDiff
	if old.rulesHash != fresh.rulesHash {
		d.Changed = append(d.Changed, fmt.Sprintf("rules hash %q -> %q", old.rulesHash, fresh.rulesHash))
	}
	if old.treeHash != fresh.treeHash {
		d.Changed = append(d.Changed, fmt.Sprintf("tree hash %q -> %q", old.treeHash, fresh.treeHash))
	}
	diffDirs(&d, old.dirs, fresh.dirs)
	d.Changed = append(d.Changed, diffStrings("layer", old.layers, fresh.layers)...)
	d.Changed = append(d.Changed, diffStrings("edge", old.edges, fresh.edges)...)
	return d
}

// diffDirs files built-state flips of real directories as added or removed; glob rows and descriptions as changed.
func diffDirs(d *ReadmeDiff, old, fresh map[string]treeDir) {
	for _, dir := range unionKeys(old, fresh) {
		o, inOld := old[dir]
		n, inNew := fresh[dir]
		if hasWildcard(dir) || o.built == n.built {
			if note := dirNote(dir, o, n, inOld, inNew); note != "" {
				d.Changed = append(d.Changed, note)
			}
			continue
		}
		if n.built {
			d.Added = append(d.Added, dir)
		} else {
			d.Removed = append(d.Removed, dir)
		}
	}
}

func dirNote(dir string, o, n treeDir, inOld, inNew bool) string {
	switch {
	case o.built != n.built:
		return fmt.Sprintf("%s: holds code %t -> %t", dir, o.built, n.built)
	case inOld && inNew && o.about != n.about:
		return fmt.Sprintf("%s: description %q -> %q", dir, o.about, n.about)
	case inOld != inNew:
		return fmt.Sprintf("%s: listed %t -> %t", dir, inOld, inNew)
	}
	return ""
}

func diffStrings(what string, old, fresh map[string]string) []string {
	var out []string
	for _, key := range unionKeys(old, fresh) {
		o, inOld := old[key]
		n, inNew := fresh[key]
		switch {
		case !inOld:
			out = append(out, fmt.Sprintf("%s %s: new (%s)", what, key, n))
		case !inNew:
			out = append(out, fmt.Sprintf("%s %s: gone (was %s)", what, key, o))
		case o != n:
			out = append(out, fmt.Sprintf("%s %s: %s -> %s", what, key, o, n))
		}
	}
	return out
}

func unionKeys[V any](a, b map[string]V) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var keys []string
	for _, m := range []map[string]V{a, b} {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}
