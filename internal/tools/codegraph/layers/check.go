package layers

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
)

// BlankImport is one `_ "..."` import line; only local targets are violations (D15).
type BlankImport struct {
	FromPkg string
	ToPkg   string
	File    string
	Line    int
	IsTest  bool
}

// CheckInput is everything Check reads; it never touches the disk or a database itself.
type CheckInput struct {
	Module       string
	Packages     []graph.Node
	Imports      []graph.Edge
	PkgEdges     []graph.PkgEdge
	Symbols      []graph.Node
	BlankImports []BlankImport
	Quality      []graph.QualityFinding
	Complete     bool
	Targets      []string
	IncludeTests bool
}

type pkgInfo struct {
	id      graph.NodeID
	dir     string
	asg     Assignment
	ok      bool
	ignored bool
}

type rowKey struct {
	kind     graph.ViolationKind
	from, to graph.NodeID
}

// site is one import fact in package terms, whether it came from file edges or package roll-ups.
type site struct {
	from, to graph.NodeID
	file     string
	line     int
	sites    int
	isTest   bool
}

type checker struct {
	rules   graph.Rules
	in      CheckInput
	pkgs    map[graph.NodeID]*pkgInfo
	listed  []graph.NodeID
	origins map[graph.NodeID]graph.Origin
	rows    map[rowKey]*graph.Violation
	sites   []site
}

// Check evaluates the rules against the input graph; it only reports, never fails the caller (R40).
func Check(rules graph.Rules, in CheckInput) graph.CheckReport {
	c := newChecker(rules, in)
	c.checkUnassigned()
	c.checkImports()
	c.checkShape()
	c.checkBlank()
	c.checkCycles()
	viols := applyWaivers(rules.Allow, c.sorted(), today())
	viols = filterTargets(viols, in.Targets)
	in.Quality = filterQuality(in.Quality, in.Targets)
	return summarize(viols, in)
}

// Warnings lists rule-file notes that are not violations, such as a module path that differs from go.mod.
func Warnings(rules graph.Rules, in CheckInput) []string {
	var notes []string
	if rules.Module != "" && in.Module != "" && rules.Module != in.Module {
		notes = append(notes, fmt.Sprintf("layers.toml module %q differs from go.mod module %q", rules.Module, in.Module))
	}
	return notes
}

func newChecker(rules graph.Rules, in CheckInput) *checker {
	c := &checker{
		rules:   rules,
		in:      in,
		pkgs:    map[graph.NodeID]*pkgInfo{},
		origins: map[graph.NodeID]graph.Origin{},
		rows:    map[rowKey]*graph.Violation{},
	}
	for _, node := range in.Packages {
		if node.Origin != "" && node.Origin != graph.OriginLocal {
			c.origins[node.ID] = node.Origin
			continue
		}
		if node.ID.Prefix() != "pkg" {
			continue
		}
		if _, seen := c.pkgs[node.ID]; !seen {
			c.listed = append(c.listed, node.ID)
		}
		c.info(node.ID)
	}
	slices.Sort(c.listed)
	c.sites = c.collectSites()
	return c
}

// info resolves a local package id to its layer once; ids seen only as import targets are resolved the same way.
func (c *checker) info(id graph.NodeID) *pkgInfo {
	if p, ok := c.pkgs[id]; ok {
		return p
	}
	dir := normalizePath(id.Value())
	p := &pkgInfo{id: id, dir: dir, ignored: IsIgnored(c.rules, dir)}
	if !p.ignored {
		p.asg, p.ok = Assign(c.rules, dir)
	}
	c.pkgs[id] = p
	return p
}

func (c *checker) module() string {
	if c.in.Module != "" {
		return c.in.Module
	}
	return c.rules.Module
}

func (c *checker) skipTest(isTest bool) bool {
	return isTest && c.rules.Tests == graph.TestsExempt && !c.in.IncludeTests
}

func (c *checker) collectSites() []site {
	var out []site
	if len(c.in.Imports) == 0 {
		for _, e := range c.in.PkgEdges {
			out = append(out, site{from: e.From, to: c.target(e.To), sites: max(e.Sites, 1), isTest: e.IsTest})
		}
		return out
	}
	for _, e := range c.in.Imports {
		if e.Kind != "" && e.Kind != graph.EdgeImports {
			continue
		}
		out = append(out, site{
			from: owningPackage(e.From), to: c.target(e.To), file: e.File, line: e.Line,
			sites: max(e.Count, 1), isTest: e.IsTest,
		})
	}
	return out
}

// owningPackage maps a file id to its directory's package; Go keeps one package per directory.
func owningPackage(id graph.NodeID) graph.NodeID {
	if id.Prefix() == "file" {
		return graph.NodeID("pkg:" + normalizePath(path.Dir(id.Value())))
	}
	return id
}

// target rewrites an ext: id that is really inside the module into its local pkg: id.
func (c *checker) target(id graph.NodeID) graph.NodeID {
	if id.Prefix() != "ext" {
		return id
	}
	if local, ok := c.fromImportPath(id.Value()); ok {
		return local
	}
	return id
}

func (c *checker) fromImportPath(importPath string) (graph.NodeID, bool) {
	if mod := c.module(); mod != "" {
		if importPath == mod {
			return "pkg:.", true
		}
		if rest, ok := strings.CutPrefix(importPath, mod+"/"); ok {
			return graph.NodeID("pkg:" + rest), true
		}
	}
	if _, ok := c.pkgs[graph.NodeID("pkg:"+importPath)]; ok {
		return graph.NodeID("pkg:" + importPath), true
	}
	return "", false
}

// localID accepts a pkg:, file: or ext: id, an import path or a directory and reports whether it is local.
func (c *checker) localID(ref string) (graph.NodeID, bool) {
	id := graph.NodeID(ref)
	switch id.Prefix() {
	case "pkg":
		return id, true
	case "file":
		return owningPackage(id), true
	case "ext":
		return c.fromImportPath(id.Value())
	}
	return c.fromImportPath(ref)
}

func (c *checker) add(v graph.Violation) {
	key := rowKey{kind: v.Kind, from: v.From, to: v.To}
	row, ok := c.rows[key]
	if !ok {
		c.rows[key] = &v
		return
	}
	row.Sites += v.Sites
	if v.File == "" {
		return
	}
	if row.File == "" || v.File < row.File || (v.File == row.File && v.Line < row.Line) {
		row.File, row.Line = v.File, v.Line
	}
}

func (c *checker) checkUnassigned() {
	for _, id := range c.listed {
		p := c.info(id)
		if p.ignored || p.ok {
			continue
		}
		c.add(graph.Violation{
			Kind: graph.ViolUnassigned, From: id, Sites: 1,
			Reason: "no layer in layers.toml claims " + p.dir,
		})
	}
}

func (c *checker) checkImports() {
	for _, s := range c.sites {
		if c.skipTest(s.isTest) || s.from.Prefix() != "pkg" {
			continue
		}
		from := c.info(s.from)
		if from.ignored || !from.ok {
			continue
		}
		if s.to.Prefix() == "pkg" {
			c.checkLocal(from, s)
			continue
		}
		c.checkExternal(from, s)
	}
}

func (c *checker) checkLocal(from *pkgInfo, s site) {
	to := c.info(s.to)
	if to.ignored || !to.ok || to.id == from.id {
		return
	}
	kind := classify(from.asg, to.asg)
	if kind == "" {
		return
	}
	c.add(graph.Violation{
		Kind: kind, From: from.id, To: to.id, FromLayer: from.asg.Layer.Name, ToLayer: to.asg.Layer.Name,
		File: s.file, Line: s.line, Sites: s.sites,
	})
}

// classify applies rank, within and reach; an empty result means the import is allowed.
func classify(from, to Assignment) graph.ViolationKind {
	fr, tr := from.Layer.Rank, to.Layer.Rank
	switch {
	case fr < tr:
		return graph.ViolUpward
	case fr == tr:
		if from.Layer.Name != to.Layer.Name {
			return graph.ViolSideways
		}
		if from.Layer.Within == graph.WithinIsolated && from.Unit != to.Unit {
			return graph.ViolSideways
		}
		return ""
	case from.Layer.Reach == graph.ReachNextLower && tr != fr-1:
		return graph.ViolSkip
	}
	return ""
}

func (c *checker) checkExternal(from *pkgInfo, s site) {
	if from.asg.Layer.External != graph.ExternalStd || c.originOf(s.to) != graph.OriginExternal {
		return
	}
	c.add(graph.Violation{
		Kind: graph.ViolExternal, From: from.id, To: s.to, FromLayer: from.asg.Layer.Name,
		File: s.file, Line: s.line, Sites: s.sites,
		Reason: fmt.Sprintf("layer %s allows the standard library only", from.asg.Layer.Name),
	})
}

// originOf trusts a listed origin, else uses the Go rule that only third-party paths have a dot in the first element.
func (c *checker) originOf(id graph.NodeID) graph.Origin {
	if o, ok := c.origins[id]; ok {
		return o
	}
	first, _, _ := strings.Cut(id.Value(), "/")
	if strings.Contains(first, ".") {
		return graph.OriginExternal
	}
	return graph.OriginStd
}

func (c *checker) checkShape() {
	for _, sym := range c.in.Symbols {
		if sym.IsTest || sym.SymKind == "" {
			continue
		}
		p := c.info(symbolPackage(sym))
		if p.ignored || !p.ok || len(p.asg.Layer.Declares) == 0 {
			continue
		}
		if slices.Contains(p.asg.Layer.Declares, sym.SymKind) {
			continue
		}
		c.add(graph.Violation{
			Kind: graph.ViolShape, From: p.id, To: sym.ID, FromLayer: p.asg.Layer.Name, ToLayer: p.asg.Layer.Name,
			File: sym.File, Line: sym.Line, Sites: 1,
			Reason: fmt.Sprintf("top-level %s; layer %s declares only %s", sym.SymKind, p.asg.Layer.Name,
				joinKinds(p.asg.Layer.Declares)),
		})
	}
}

// symbolPackage prefers the Pkg field; otherwise sym:<dir>.<Name> splits at the first dot after the last slash.
func symbolPackage(sym graph.Node) graph.NodeID {
	if sym.Pkg != "" {
		return sym.Pkg
	}
	value := sym.ID.Value()
	slash := strings.LastIndex(value, "/")
	if dot := strings.Index(value[slash+1:], "."); dot >= 0 {
		return graph.NodeID("pkg:" + value[:slash+1+dot])
	}
	return graph.NodeID("pkg:" + value)
}

func joinKinds(kinds []graph.SymbolKind) string {
	parts := make([]string, len(kinds))
	for i, k := range kinds {
		parts[i] = string(k)
	}
	return strings.Join(parts, ", ")
}

func (c *checker) checkBlank() {
	for _, b := range c.in.BlankImports {
		if c.skipTest(b.IsTest) {
			continue
		}
		toID, local := c.localID(b.ToPkg)
		fromID, fromLocal := c.localID(b.FromPkg)
		if !local || !fromLocal {
			continue
		}
		from, to := c.info(fromID), c.info(toID)
		if from.ignored || to.ignored {
			continue
		}
		c.add(graph.Violation{
			Kind: graph.ViolBlankImport, From: fromID, To: toID, FromLayer: layerName(from), ToLayer: layerName(to),
			File: b.File, Line: b.Line, Sites: 1,
			Reason: "blank import of a local package hides a side-effect dependency",
		})
	}
}

func layerName(p *pkgInfo) graph.LayerName {
	if !p.ok {
		return ""
	}
	return p.asg.Layer.Name
}

// cycleGraphs holds the package and unit graphs; test edges are left out because Go allows those loops.
type cycleGraphs struct {
	pkgAdj    map[string]map[string]bool
	unitAdj   map[string]map[string]bool
	unitLayer map[string]graph.LayerName
}

func (c *checker) checkCycles() {
	g := cycleGraphs{
		pkgAdj: map[string]map[string]bool{}, unitAdj: map[string]map[string]bool{},
		unitLayer: map[string]graph.LayerName{},
	}
	for _, s := range c.sites {
		if s.isTest || s.from.Prefix() != "pkg" || s.to.Prefix() != "pkg" || s.from == s.to {
			continue
		}
		g.add(c.info(s.from), c.info(s.to))
	}
	explained := c.reportPackageCycles(g.pkgAdj)
	c.reportUnitCycles(g.unitAdj, g.unitLayer, explained)
}

func (g cycleGraphs) add(from, to *pkgInfo) {
	if from.ignored || to.ignored {
		return
	}
	addArc(g.pkgAdj, string(from.id), string(to.id))
	if !from.ok || !to.ok || from.asg.Unit == to.asg.Unit {
		return
	}
	g.unitLayer[from.asg.Unit], g.unitLayer[to.asg.Unit] = from.asg.Layer.Name, to.asg.Layer.Name
	addArc(g.unitAdj, from.asg.Unit, to.asg.Unit)
}

func addArc(adj map[string]map[string]bool, from, to string) {
	if adj[from] == nil {
		adj[from] = map[string]bool{}
	}
	adj[from][to] = true
	if adj[to] == nil {
		adj[to] = map[string]bool{}
	}
}

// reportPackageCycles returns the unit sets the package cycles already cover, so unit cycles are not repeated.
func (c *checker) reportPackageCycles(adj map[string]map[string]bool) map[string]bool {
	explained := map[string]bool{}
	sorted := sortedAdjacency(adj)
	for _, scc := range stronglyConnected(sorted) {
		cycle := cyclePath(scc, sorted)
		from, to := c.info(graph.NodeID(cycle[0])), c.info(graph.NodeID(cycle[1]))
		for i, id := range cycle {
			cycle[i] = graph.NodeID(id).Value()
		}
		c.add(graph.Violation{
			Kind: graph.ViolCycle, From: from.id, To: to.id, FromLayer: layerName(from), ToLayer: layerName(to),
			Sites: len(cycle) - 1, Reason: "cycle: " + strings.Join(cycle, " -> "),
		})
		explained[c.unitKey(scc)] = true
	}
	return explained
}

func (c *checker) unitKey(members []string) string {
	seen := map[string]bool{}
	var units []string
	for _, m := range members {
		p := c.info(graph.NodeID(m))
		if p.ok && !seen[p.asg.Unit] {
			seen[p.asg.Unit] = true
			units = append(units, p.asg.Unit)
		}
	}
	sort.Strings(units)
	return strings.Join(units, "\n")
}

func (c *checker) reportUnitCycles(adj map[string]map[string]bool, layerOf map[string]graph.LayerName,
	explained map[string]bool) {
	sorted := sortedAdjacency(adj)
	for _, scc := range stronglyConnected(sorted) {
		if explained[strings.Join(scc, "\n")] {
			continue
		}
		cycle := cyclePath(scc, sorted)
		c.add(graph.Violation{
			Kind: graph.ViolCycle, From: graph.NodeID("pkg:" + cycle[0]), To: graph.NodeID("pkg:" + cycle[1]),
			FromLayer: layerOf[cycle[0]], ToLayer: layerOf[cycle[1]],
			Sites: len(cycle) - 1, Reason: "unit cycle: " + strings.Join(cycle, " -> "),
		})
	}
}

func (c *checker) sorted() []graph.Violation {
	out := make([]graph.Violation, 0, len(c.rows))
	for _, v := range c.rows {
		out = append(out, *v)
	}
	sortViolations(out)
	return out
}

func sortViolations(viols []graph.Violation) {
	sort.Slice(viols, func(i, j int) bool {
		a, b := viols[i], viols[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.From != b.From {
			return a.From < b.From
		}
		return a.To < b.To
	})
}

func today() string {
	return time.Now().UTC().Format(untilLayout)
}

// applyWaivers marks matched rows waived and appends a stale_waiver row for each unused or expired [[allow]] row.
func applyWaivers(allow []graph.Waiver, viols []graph.Violation, now string) []graph.Violation {
	used := markWaived(allow, viols, now)
	for j, w := range allow {
		expired := w.Until != "" && w.Until < now
		if used[j] && !expired {
			continue
		}
		var notes []string
		if expired {
			notes = append(notes, "expired "+w.Until)
		}
		if !used[j] {
			notes = append(notes, "matches no violation")
		}
		viols = append(viols, graph.Violation{
			Kind: graph.ViolStaleWaiver, From: graph.NodeID("pkg:" + w.From), To: graph.NodeID("pkg:" + w.To),
			Sites: 1, Reason: strings.Join(notes, "; ") + ": " + w.Reason,
		})
	}
	sortViolations(viols)
	return viols
}

// markWaived waives each row with its first matching live [[allow]] row; an expired row is used but waives nothing.
func markWaived(allow []graph.Waiver, viols []graph.Violation, now string) []bool {
	used := make([]bool, len(allow))
	for i := range viols {
		v := &viols[i]
		for j, w := range allow {
			if !MatchGlob(w.From, v.From.Value()) || !MatchGlob(w.To, v.To.Value()) {
				continue
			}
			used[j] = true
			if w.Until == "" || w.Until >= now {
				v.Waived, v.Reason = true, w.Reason
				break
			}
		}
	}
	return used
}

// filterTargets keeps rows whose From package is under a target, and stale waivers whose From glob covers a target.
func filterTargets(viols []graph.Violation, targets []string) []graph.Violation {
	if len(targets) == 0 {
		return viols
	}
	out := viols[:0]
	for _, v := range viols {
		covers := v.Kind == graph.ViolStaleWaiver && slices.ContainsFunc(targets, func(t string) bool {
			return MatchGlob(v.From.Value(), normalizePath(strings.TrimPrefix(t, "pkg:")))
		})
		if covers || MatchesTarget(targets, v.From.Value()) {
			out = append(out, v)
		}
	}
	return out
}

// filterQuality keeps findings whose file sits in a targeted package; the caller's slice is left untouched.
func filterQuality(findings []graph.QualityFinding, targets []string) []graph.QualityFinding {
	if len(targets) == 0 {
		return findings
	}
	var out []graph.QualityFinding
	for _, q := range findings {
		if MatchesTarget(targets, path.Dir(q.File)) {
			out = append(out, q)
		}
	}
	return out
}

// MatchesTarget reports whether a package directory is one of the targets or sits below one.
func MatchesTarget(targets []string, dir string) bool {
	for _, t := range targets {
		p := normalizePath(strings.TrimPrefix(t, "pkg:"))
		if MatchGlob(p, dir) || MatchGlob(p+"/**", dir) {
			return true
		}
	}
	return false
}

func summarize(viols []graph.Violation, in CheckInput) graph.CheckReport {
	report := graph.CheckReport{
		Violations: viols, ByKind: map[graph.ViolationKind]int{}, Quality: in.Quality, Complete: in.Complete,
	}
	if report.Violations == nil {
		report.Violations = []graph.Violation{}
	}
	bySites := map[graph.NodeID]int{}
	unwaived := 0
	for _, v := range viols {
		if v.Waived {
			report.Waived++
			continue
		}
		unwaived++
		report.ByKind[v.Kind]++
		if v.To != "" {
			bySites[v.To] += v.Sites
		}
	}
	for to, n := range bySites {
		report.ByTarget = append(report.ByTarget, graph.TargetCount{To: to, Sites: n})
	}
	sort.Slice(report.ByTarget, func(i, j int) bool {
		a, b := report.ByTarget[i], report.ByTarget[j]
		if a.Sites != b.Sites {
			return a.Sites > b.Sites
		}
		return a.To < b.To
	})
	report.Clean = in.Complete && unwaived == 0
	return report
}

func sortedAdjacency(adj map[string]map[string]bool) map[string][]string {
	out := make(map[string][]string, len(adj))
	for from, tos := range adj {
		list := make([]string, 0, len(tos))
		for to := range tos {
			list = append(list, to)
		}
		sort.Strings(list)
		out[from] = list
	}
	return out
}

// tarjan holds Tarjan's strongly-connected-component state; nodes are visited in sorted order for stable output.
type tarjan struct {
	adj     map[string][]string
	index   map[string]int
	low     map[string]int
	onStack map[string]bool
	stack   []string
	next    int
	out     [][]string
}

// stronglyConnected returns every component with more than one member, each sorted, in sorted order.
func stronglyConnected(adj map[string][]string) [][]string {
	var multi [][]string
	for _, scc := range allComponents(adj) {
		if len(scc) > 1 {
			multi = append(multi, scc)
		}
	}
	sort.Slice(multi, func(i, j int) bool { return multi[i][0] < multi[j][0] })
	return multi
}

func (t *tarjan) visit(n string) {
	t.index[n], t.low[n] = t.next, t.next
	t.next++
	t.stack = append(t.stack, n)
	t.onStack[n] = true
	for _, m := range t.adj[n] {
		if _, seen := t.index[m]; !seen {
			t.visit(m)
			t.low[n] = min(t.low[n], t.low[m])
		} else if t.onStack[m] {
			t.low[n] = min(t.low[n], t.index[m])
		}
	}
	if t.low[n] != t.index[n] {
		return
	}
	var scc []string
	for {
		top := t.stack[len(t.stack)-1]
		t.stack = t.stack[:len(t.stack)-1]
		t.onStack[top] = false
		scc = append(scc, top)
		if top == n {
			break
		}
	}
	sort.Strings(scc)
	t.out = append(t.out, scc)
}

// allComponents returns every component, singletons included, as Tarjan emits them: successors before predecessors.
func allComponents(adj map[string][]string) [][]string {
	t := &tarjan{adj: adj, index: map[string]int{}, low: map[string]int{}, onStack: map[string]bool{}}
	nodes := make([]string, 0, len(adj))
	for n := range adj {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	for _, n := range nodes {
		if _, seen := t.index[n]; !seen {
			t.visit(n)
		}
	}
	return t.out
}

// cyclePath is the shortest cycle from the component's smallest member back to itself, found breadth-first.
func cyclePath(scc []string, adj map[string][]string) []string {
	member := make(map[string]bool, len(scc))
	for _, n := range scc {
		member[n] = true
	}
	start := scc[0]
	parent := map[string]string{}
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range adj[cur] {
			if next == start {
				return unwind(parent, cur, start)
			}
			if !member[next] || seen[next] {
				continue
			}
			seen[next], parent[next] = true, cur
			queue = append(queue, next)
		}
	}
	return append(append([]string{}, scc...), start)
}

func unwind(parent map[string]string, last, start string) []string {
	var rev []string
	for cur := last; cur != start; cur = parent[cur] {
		rev = append(rev, cur)
	}
	slices.Reverse(rev)
	cycle := make([]string, 0, len(rev)+2)
	cycle = append(cycle, start)
	cycle = append(cycle, rev...)
	return append(cycle, start)
}
