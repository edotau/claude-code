package layers

import (
	"fmt"
	"path"
	"slices"
	"sort"

	"github.com/edotau/claude-code/internal/core/graph"
)

// unassignedGroup names the layer-view bucket for packages no layer claims.
const unassignedGroup = "unassigned"

// unassignedRank sorts after every real rank in views; real ranks are never negative.
const unassignedRank = -1

// violationSeverity orders edge violations so a group edge shows its worst package-level breach.
var violationSeverity = map[graph.ViolationKind]int{
	graph.ViolUpward:      5,
	graph.ViolSideways:    4,
	graph.ViolSkip:        3,
	graph.ViolCycle:       2,
	graph.ViolBlankImport: 1,
}

type groupAcc struct {
	group graph.Group
	order int
}

type pkgPair struct{ from, to graph.NodeID }

type groupPair struct{ from, to string }

type viewBuilder struct {
	rules    graph.Rules
	level    graph.ViewLevel
	pkgGroup map[graph.NodeID]string
	groups   map[string]*groupAcc
	adj      map[string]map[string]bool
}

// BuildView rolls packages, files and package edges up to the requested level; edges inside one group are dropped.
func BuildView(rules graph.Rules, level graph.ViewLevel, pkgs []graph.Node, files []graph.Node,
	pkgEdges []graph.PkgEdge, violations []graph.Violation) graph.View {
	if level == "" {
		level = graph.ViewLayer
	}
	b := &viewBuilder{
		rules: rules, level: level, pkgGroup: map[graph.NodeID]string{}, groups: map[string]*groupAcc{},
		adj: map[string]map[string]bool{},
	}
	if level == graph.ViewLayer {
		for i, layer := range rules.Layers {
			b.groups[string(layer.Name)] = &groupAcc{group: graph.Group{Name: string(layer.Name), Rank: layer.Rank}, order: i}
		}
	}
	local := b.localPackages(pkgs, pkgEdges)
	levels := topoLevels(b.adj)
	for _, id := range local {
		b.place(id, levels[string(id)])
	}
	b.countFiles(files)
	groups := b.sortedGroups()
	return graph.View{Level: level, Groups: groups, Edges: b.edges(groups, pkgEdges, violations)}
}

// localPackages lists non-ignored local packages, from the node list and from edge endpoints, and fills adj.
func (b *viewBuilder) localPackages(pkgs []graph.Node, pkgEdges []graph.PkgEdge) []graph.NodeID {
	seen := map[graph.NodeID]bool{}
	var out []graph.NodeID
	for _, p := range pkgs {
		if p.Origin == "" || p.Origin == graph.OriginLocal {
			out = b.keep(seen, out, p.ID)
		}
	}
	for _, e := range pkgEdges {
		out = b.keep(seen, out, e.From)
		out = b.keep(seen, out, e.To)
		if seen[e.From] && seen[e.To] && !e.IsTest && e.From != e.To {
			addArc(b.adj, string(e.From), string(e.To))
		}
	}
	slices.Sort(out)
	return out
}

// keep appends a local, non-ignored package once; seen doubles as the "is a view package" set.
func (b *viewBuilder) keep(seen map[graph.NodeID]bool, out []graph.NodeID, id graph.NodeID) []graph.NodeID {
	if seen[id] || id.Prefix() != "pkg" || IsIgnored(b.rules, id.Value()) {
		return out
	}
	seen[id] = true
	return append(out, id)
}

// topoLevels gives each package the longest non-test import path below it; a cycle's members share one level.
func topoLevels(adj map[string]map[string]bool) map[string]int {
	sorted := sortedAdjacency(adj)
	levels := map[string]int{}
	for _, scc := range allComponents(sorted) {
		member := make(map[string]bool, len(scc))
		for _, n := range scc {
			member[n] = true
		}
		level := 0
		for _, n := range scc {
			for _, m := range sorted[n] {
				if !member[m] {
					level = max(level, levels[m]+1)
				}
			}
		}
		for _, n := range scc {
			levels[n] = level
		}
	}
	return levels
}

func (b *viewBuilder) place(id graph.NodeID, topo int) {
	dir := normalizePath(id.Value())
	asg, ok := Assign(b.rules, dir)
	name, rank := dir, unassignedRank
	if ok {
		rank = asg.Layer.Rank
	}
	switch b.level {
	case graph.ViewLayer:
		name = unassignedGroup
		if ok {
			name = string(asg.Layer.Name)
		}
	case graph.ViewDir:
		if ok {
			name = asg.Unit
		}
	case graph.ViewTopoLevel:
		name, rank = fmt.Sprintf("level %d", topo), topo
	}
	acc := b.groups[name]
	if acc == nil {
		acc = &groupAcc{group: graph.Group{Name: name, Rank: rank}, order: len(b.rules.Layers)}
		b.groups[name] = acc
	}
	acc.group.Packages++
	acc.group.Built = true
	b.pkgGroup[id] = name
}

func (b *viewBuilder) countFiles(files []graph.Node) {
	for _, f := range files {
		pkg := f.Pkg
		if pkg == "" {
			p := f.Path
			if p == "" {
				p = f.ID.Value()
			}
			pkg = graph.NodeID("pkg:" + normalizePath(path.Dir(p)))
		}
		name, ok := b.pkgGroup[pkg]
		if !ok {
			continue
		}
		b.groups[name].group.Files++
		b.groups[name].group.Lines += f.Lines
		if f.IsTest {
			b.groups[name].group.TestLines += f.Lines
		}
	}
}

// sortedGroups keeps rule order for layer views, else rank then name, with unassigned buckets last.
func (b *viewBuilder) sortedGroups() []graph.Group {
	accs := make([]*groupAcc, 0, len(b.groups))
	for _, acc := range b.groups {
		accs = append(accs, acc)
	}
	sort.Slice(accs, func(i, j int) bool {
		a, c := accs[i], accs[j]
		if (a.group.Rank == unassignedRank) != (c.group.Rank == unassignedRank) {
			return c.group.Rank == unassignedRank
		}
		if a.order != c.order {
			return a.order < c.order
		}
		if a.group.Rank != c.group.Rank {
			return a.group.Rank < c.group.Rank
		}
		return a.group.Name < c.group.Name
	})
	out := make([]graph.Group, len(accs))
	for i, acc := range accs {
		out[i] = acc.group
	}
	return out
}

func (b *viewBuilder) edges(groups []graph.Group, pkgEdges []graph.PkgEdge, viols []graph.Violation) []graph.GroupEdge {
	worst := worstByPair(viols)
	pairs := map[groupPair]*graph.GroupEdge{}
	counted := map[pkgPair]bool{}
	for _, e := range pkgEdges {
		if e.IsTest && b.rules.Tests == graph.TestsExempt {
			continue
		}
		from, fromOK := b.pkgGroup[e.From]
		to, toOK := b.pkgGroup[e.To]
		if !fromOK || !toOK || from == to {
			continue
		}
		key := groupPair{from: from, to: to}
		ge := pairs[key]
		if ge == nil {
			ge = &graph.GroupEdge{From: from, To: to}
			pairs[key] = ge
		}
		ge.Sites += max(e.Sites, 1)
		pp := pkgPair{from: e.From, to: e.To}
		if !counted[pp] {
			counted[pp] = true
			ge.Packages++
		}
		if kind := worst[pp]; violationSeverity[kind] > violationSeverity[ge.Violation] {
			ge.Violation = kind
		}
	}
	return sortEdges(groups, pairs)
}

func worstByPair(viols []graph.Violation) map[pkgPair]graph.ViolationKind {
	worst := map[pkgPair]graph.ViolationKind{}
	for _, v := range viols {
		if v.Waived || violationSeverity[v.Kind] == 0 {
			continue
		}
		key := pkgPair{from: v.From, to: v.To}
		if violationSeverity[v.Kind] > violationSeverity[worst[key]] {
			worst[key] = v.Kind
		}
	}
	return worst
}

func sortEdges(groups []graph.Group, pairs map[groupPair]*graph.GroupEdge) []graph.GroupEdge {
	index := make(map[string]int, len(groups))
	for i, g := range groups {
		index[g.Name] = i
	}
	out := make([]graph.GroupEdge, 0, len(pairs))
	for _, ge := range pairs {
		out = append(out, *ge)
	}
	sort.Slice(out, func(i, j int) bool {
		a, c := out[i], out[j]
		if index[a.From] != index[c.From] {
			return index[a.From] > index[c.From]
		}
		return index[a.To] > index[c.To]
	})
	return out
}
