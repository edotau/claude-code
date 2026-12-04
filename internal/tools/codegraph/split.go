package codegraph

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// Hub threshold: a package is a hub when at least this many packages, or a tenth of the tree, import it.
const (
	hubMinImporters = 5
	hubTreeFraction = 10
)

type fileRow struct {
	id     int64
	path   string
	lang   graph.Lang
	lines  int
	isTest bool
	hash   string
	state  string
}

// packageFiles lists indexed files by package directory in path order; codeOnly drops Markdown-only directories.
func (idx *Index) packageFiles(ctx context.Context, codeOnly bool) (map[string][]fileRow, error) {
	files := make(map[string][]fileRow)
	err := queryRows(ctx, idx.db, `SELECT p.path, f.id, f.path, f.lang, fl.lines, f.is_test, fl.hash, fl.state
		FROM nodes f JOIN files fl ON fl.node = f.id JOIN nodes p ON p.id = f.pkg
		WHERE f.kind = 'file' AND (NOT ? OR p.lang <> 'markdown') ORDER BY f.path`, []any{boolInt(codeOnly)},
		func(rows *sql.Rows) error {
			var dir string
			var row fileRow
			err := rows.Scan(&dir, &row.id, &row.path, &row.lang, &row.lines, &row.isTest, &row.hash, &row.state)
			if err != nil {
				return err
			}
			files[dir] = append(files[dir], row)
			return nil
		})
	return files, err
}

func cleanTarget(target string) string {
	target = strings.TrimSpace(target)
	if id := graph.NodeID(target); id.Prefix() == "pkg" || id.Prefix() == "file" {
		target = id.Value()
	}
	if hasGlob(target) {
		return target
	}
	return path.Clean(strings.TrimPrefix(target, "./"))
}

func matchDir(target, dir string) bool {
	if hasGlob(target) {
		return layers.MatchGlob(target, dir)
	}
	return target == "." || dir == target || strings.HasPrefix(dir, target+"/")
}

// scopeDirs expands targets to package directories: a directory covers its subtree, a file stands for its package.
func scopeDirs(targets []string, files map[string][]fileRow) ([]string, []string) {
	set := make(map[string]bool)
	var missing []string
	for _, raw := range targets {
		target, found := cleanTarget(raw), false
		for dir, rows := range files {
			match := matchDir(target, dir) || slices.ContainsFunc(rows, func(row fileRow) bool {
				return row.path == target || (hasGlob(target) && layers.MatchGlob(target, row.path))
			})
			if match {
				set[dir], found = true, true
			}
		}
		if !found {
			missing = append(missing, raw)
		}
	}
	if len(targets) == 0 {
		for dir := range files {
			set[dir] = true
		}
	}
	dirs := make([]string, 0, len(set))
	for dir := range set {
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	return dirs, missing
}

// splitUnit is what packing may not divide: one package, or one import cycle.
type splitUnit struct {
	dirs []string
	wave int
}

type splitter struct {
	q        graph.Query
	by       graph.SplitBy
	files    map[string][]fileRow
	scope    []string
	inScope  map[string]bool
	deps     map[string][]string
	proj     map[string][]string
	rules    graph.Rules
	hasRules bool
	cochange map[[2]string]int
	notes    []string
}

func (idx *Index) newSplitter(ctx context.Context, q graph.Query) (*splitter, []string, error) {
	s := &splitter{q: q, by: q.By, inScope: make(map[string]bool)}
	var err error
	if s.files, err = idx.packageFiles(ctx, true); err != nil {
		return nil, nil, err
	}
	if s.deps, err = idx.importGraph(ctx, false); err != nil {
		return nil, nil, err
	}
	if s.rules, s.hasRules, err = idx.rules(q.Rules); err != nil {
		return nil, nil, err
	}
	if s.cochange, err = idx.packageCochange(ctx); err != nil {
		return nil, nil, err
	}
	if s.by == graph.SplitLayer && !s.hasRules {
		s.notes = append(s.notes, "no rule file: split by level instead of layer")
		s.by = graph.SplitLevel
	}
	if s.by == "" {
		s.by = graph.SplitLevel
		if s.hasRules {
			s.by = graph.SplitLayer
		}
	}
	scope, missing := scopeDirs(q.Targets, s.files)
	s.scope = scope
	for _, dir := range scope {
		s.inScope[dir] = true
	}
	var unresolved []string
	for _, target := range missing {
		unresolved = append(unresolved, idx.unresolvedNote(ctx, target))
	}
	s.project()
	return s, unresolved, nil
}

// packageCochange sums co_change counts between files of two different packages, keyed both ways.
func (idx *Index) packageCochange(ctx context.Context) (map[[2]string]int, error) {
	weights := make(map[[2]string]int)
	err := queryRows(ctx, idx.db, `SELECT pa.path, pb.path, SUM(e.count) FROM edges e
		JOIN nodes a ON a.id = e.src JOIN nodes pa ON pa.id = a.pkg
		JOIN nodes b ON b.id = e.dst JOIN nodes pb ON pb.id = b.pkg
		WHERE e.kind = 'co_change' AND pa.id <> pb.id GROUP BY pa.id, pb.id`, nil, func(rows *sql.Rows) error {
		var a, b string
		var count int
		if err := rows.Scan(&a, &b, &count); err != nil {
			return err
		}
		weights[[2]string{a, b}] += count
		weights[[2]string{b, a}] += count
		return nil
	})
	return weights, err
}

// project keeps ordering through unselected packages: A -> (unselected B) -> C still puts C before A.
func (s *splitter) project() {
	s.proj = make(map[string][]string, len(s.scope))
	for _, from := range s.scope {
		seen := map[string]bool{from: true}
		stack := slices.Clone(s.deps[from])
		var found []string
		for len(stack) > 0 {
			dir := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[dir] {
				continue
			}
			seen[dir] = true
			if s.inScope[dir] {
				// A selected package carries its own edges, so the search stops there.
				found = append(found, dir)
				continue
			}
			stack = append(stack, s.deps[dir]...)
		}
		slices.Sort(found)
		s.proj[from] = found
	}
}

func (s *splitter) assignWaves() []splitUnit {
	switch s.by {
	case graph.SplitDir:
		units := make([]splitUnit, 0, len(s.scope))
		for _, dir := range s.scope {
			units = append(units, splitUnit{dirs: []string{dir}, wave: 1})
		}
		return units
	case graph.SplitLayer:
		return s.layerWaves()
	}
	return s.levelWaves()
}

// levelWaves gives each import cycle one level, the longest path below it, so a wave has no edge inside it.
func (s *splitter) levelWaves() []splitUnit {
	components, _, levels := s.componentLevels()
	units := make([]splitUnit, 0, len(components))
	for i, component := range components {
		units = append(units, splitUnit{dirs: component, wave: levels[i] + 1})
	}
	return units
}

// componentLevels condenses import cycles, dependencies first, and gives each the longest path below it.
func (s *splitter) componentLevels() ([][]string, map[string]int, []int) {
	components := stronglyConnected(s.proj)
	owner := make(map[string]int)
	for i, component := range components {
		for _, dir := range component {
			owner[dir] = i
		}
	}
	levels := make([]int, len(components))
	for i, component := range components {
		for _, dir := range component {
			for _, dep := range s.proj[dir] {
				if owner[dep] != i {
					levels[i] = max(levels[i], levels[owner[dep]]+1)
				}
			}
		}
		if len(component) > 1 {
			s.notes = append(s.notes, "import cycle kept in one part: "+strings.Join(component, ", "))
		}
	}
	return components, owner, levels
}

// layerRanks gives each scoped package its layer rank; packages matching no layer rank above every layer.
func (s *splitter) layerRanks() map[string]int {
	ranks := make(map[string]int, len(s.scope))
	top, unassigned := 0, 0
	for _, layer := range s.rules.Layers {
		top = max(top, layer.Rank)
	}
	for _, dir := range s.scope {
		ranks[dir] = top + 1
		if asg, ok := layers.Assign(s.rules, dir); ok {
			ranks[dir] = asg.Layer.Rank
		} else {
			unassigned++
		}
	}
	if unassigned > 0 {
		s.notes = append(s.notes, fmt.Sprintf("%d packages match no layer and form the last waves", unassigned))
	}
	return ranks
}

// layerWaves orders by rank, then by import level inside a rank, so every dependency sits in an earlier wave.
func (s *splitter) layerWaves() []splitUnit {
	ranks := s.layerRanks()
	components, owner, levels := s.componentLevels()
	// A component never ranks below what it imports, so an upward import still lands in an earlier wave.
	effective := make([]int, len(components))
	keys := make([][2]int, len(components))
	for i, component := range components {
		for _, dir := range component {
			effective[i] = max(effective[i], ranks[dir])
			for _, dep := range s.proj[dir] {
				effective[i] = max(effective[i], effective[owner[dep]])
			}
		}
		keys[i] = [2]int{effective[i], levels[i]}
	}
	present := slices.Clone(keys)
	slices.SortFunc(present, func(a, b [2]int) int { return cmp.Or(a[0]-b[0], a[1]-b[1]) })
	present = slices.Compact(present)
	units := make([]splitUnit, 0, len(components))
	for i, component := range components {
		units = append(units, splitUnit{dirs: component, wave: slices.Index(present, keys[i]) + 1})
	}
	return units
}

// capWaves merges adjacent waves down to max_waves; the edges this folds into a wave are counted by finish.
func (s *splitter) capWaves(units []splitUnit) ([]splitUnit, int) {
	waves := 0
	for _, unit := range units {
		waves = max(waves, unit.wave)
	}
	if s.q.MaxWaves <= 0 || waves <= s.q.MaxWaves {
		return units, waves
	}
	for i := range units {
		units[i].wave = (units[i].wave-1)*s.q.MaxWaves/waves + 1
	}
	s.notes = append(s.notes, fmt.Sprintf("merged %d waves into %d", waves, s.q.MaxWaves))
	return units, s.q.MaxWaves
}

func prefixAt(dir string, depth int) string {
	parts := strings.Split(dir, "/")
	return strings.Join(parts[:min(depth, len(parts))], "/")
}

// clusterUnits groups by the deepest shared directory prefix that still fits the part limit (0 or less: no limit).
func clusterUnits(units []splitUnit, limit int) [][]splitUnit {
	deepest := 0
	for _, unit := range units {
		deepest = max(deepest, strings.Count(unit.dirs[0], "/")+1)
	}
	best := [][]splitUnit{units}
	for depth := 1; depth <= deepest; depth++ {
		var groups [][]splitUnit
		last := ""
		for i, unit := range units {
			prefix := prefixAt(unit.dirs[0], depth)
			if i == 0 || prefix != last {
				groups = append(groups, nil)
			}
			groups[len(groups)-1] = append(groups[len(groups)-1], unit)
			last = prefix
		}
		if limit > 0 && len(groups) > limit {
			break
		}
		best = groups
	}
	return best
}

func unitPackages(units []splitUnit) int {
	total := 0
	for _, unit := range units {
		total += len(unit.dirs)
	}
	return total
}

// splitOversize divides a group above max_packages while the part limit allows; units stay whole.
func (s *splitter) splitOversize(groups [][]splitUnit) [][]splitUnit {
	total := len(groups)
	var out [][]splitUnit
	for _, group := range groups {
		count := unitPackages(group)
		pieces := 1
		if s.q.MaxPackages > 0 {
			pieces = (count + s.q.MaxPackages - 1) / s.q.MaxPackages
		}
		if s.q.MaxParts > 0 {
			pieces = min(pieces, s.q.MaxParts-total+1)
		}
		pieces = max(1, min(pieces, len(group)))
		if s.q.MaxPackages > 0 && (count+pieces-1)/pieces > s.q.MaxPackages {
			s.notes = append(s.notes, fmt.Sprintf("part at %s holds %d packages (max_parts reached)", group[0].dirs[0], count))
		}
		if pieces == 1 {
			out = append(out, group)
			continue
		}
		total += pieces - 1
		ordered := s.orderByCochange(group)
		size := (len(ordered) + pieces - 1) / pieces
		for chunk := range slices.Chunk(ordered, size) {
			out = append(out, chunk)
		}
	}
	return out
}

func (s *splitter) weight(a, b splitUnit) int {
	total := 0
	for _, x := range a.dirs {
		for _, y := range b.dirs {
			total += s.cochange[[2]string{x, y}]
		}
	}
	return total
}

// orderByCochange chains each unit to the unplaced one it changes with most; without history the order is lexical.
func (s *splitter) orderByCochange(units []splitUnit) []splitUnit {
	if len(s.cochange) == 0 || len(units) < 3 {
		return units
	}
	rest := slices.Clone(units)
	ordered := []splitUnit{rest[0]}
	rest = rest[1:]
	for len(rest) > 0 {
		pick, best := 0, -1
		for i, candidate := range rest {
			if w := s.weight(ordered[len(ordered)-1], candidate); w > best {
				pick, best = i, w
			}
		}
		ordered = append(ordered, rest[pick])
		rest = slices.Delete(rest, pick, pick+1)
	}
	return ordered
}

func commonDir(dirs []string) string {
	common := strings.Split(dirs[0], "/")
	for _, dir := range dirs[1:] {
		parts := strings.Split(dir, "/")
		n := 0
		for n < len(common) && n < len(parts) && common[n] == parts[n] {
			n++
		}
		common = common[:n]
	}
	if len(common) == 0 {
		return dirs[0]
	}
	return strings.Join(common, "/")
}

func (s *splitter) newPart(wave, n int, units []splitUnit) graph.Part {
	var dirs []string
	for _, unit := range units {
		dirs = append(dirs, unit.dirs...)
	}
	slices.Sort(dirs)
	part := graph.Part{ID: graph.PartID(fmt.Sprintf("w%d.%d", wave, n)), Wave: wave, Root: commonDir(dirs)}
	layerNames := make(map[graph.LayerName]bool)
	for _, dir := range dirs {
		part.Packages = append(part.Packages, graph.NodeID("pkg:"+dir))
		if asg, ok := layers.Assign(s.rules, dir); s.hasRules && ok {
			layerNames[asg.Layer.Name] = true
			part.Layer = asg.Layer.Name
		}
		for _, file := range s.files[dir] {
			part.Files++
			part.Lines += file.lines
			if file.isTest {
				part.Tests = append(part.Tests, file.path)
			} else {
				part.Owns = append(part.Owns, file.path)
			}
		}
	}
	if len(layerNames) != 1 {
		part.Layer = ""
	}
	slices.Sort(part.Owns)
	slices.Sort(part.Tests)
	return part
}

// pack turns each wave's units into parts and remembers which part owns each package directory.
func (s *splitter) pack(units []splitUnit, waves int) ([]graph.Part, map[string]int) {
	slices.SortFunc(units, func(a, b splitUnit) int { return strings.Compare(a.dirs[0], b.dirs[0]) })
	var parts []graph.Part
	partOf := make(map[string]int)
	for wave := 1; wave <= waves; wave++ {
		var inWave []splitUnit
		for _, unit := range units {
			if unit.wave == wave {
				inWave = append(inWave, unit)
			}
		}
		if len(inWave) == 0 {
			continue
		}
		for n, group := range s.splitOversize(clusterUnits(inWave, s.q.MaxParts)) {
			part := s.newPart(wave, n+1, group)
			for _, id := range part.Packages {
				partOf[id.Value()] = len(parts)
			}
			parts = append(parts, part)
		}
	}
	return parts, partOf
}

// finish fills cross-part facts: depends_on, outside callers, edges inside a wave, hubs, counts and the split id.
func (s *splitter) finish(parts []graph.Part, partOf map[string]int, waves int) graph.Split {
	split := graph.Split{By: s.by, Waves: waves, Counts: graph.Counts{Directories: len(s.scope), Packages: len(s.scope)}}
	importers := make(map[string][]string)
	for from, targets := range s.deps {
		for _, to := range targets {
			importers[to] = append(importers[to], from)
		}
	}
	for i := range parts {
		part := &parts[i]
		split.Counts.Files += part.Files
		for _, id := range part.Packages {
			dir := id.Value()
			for _, dep := range s.proj[dir] {
				other := parts[partOf[dep]]
				// An edge inside one part has one owner; only an edge between parts of a wave breaks parallel work.
				if other.Wave == part.Wave && other.ID != part.ID && s.by != graph.SplitDir {
					split.IntraWaveEdges++
				}
				if other.Wave < part.Wave {
					part.DependsOn = append(part.DependsOn, other.ID)
				}
			}
			for _, importer := range importers[dir] {
				if !s.inScope[importer] {
					part.Callers = append(part.Callers, graph.NodeID("pkg:"+importer))
				}
			}
		}
		part.DependsOn = sortedUnique(part.DependsOn)
		part.Callers = sortedUnique(part.Callers)
	}
	split.Parts = parts
	split.Hubs = s.hubs(importers)
	split.Notes = s.notes
	split.ID = splitID(s, parts)
	return split
}

func sortedUnique[T ~string](values []T) []T {
	slices.Sort(values)
	return slices.Compact(values)
}

func (s *splitter) hubs(importers map[string][]string) []graph.NodeID {
	threshold := max(hubMinImporters, len(s.files)/hubTreeFraction)
	var hubs []graph.NodeID
	for _, dir := range s.scope {
		if len(importers[dir]) >= threshold {
			hubs = append(hubs, graph.NodeID("pkg:"+dir))
		}
	}
	return hubs
}

// splitID is stable for one split key, part layout and owned file set.
func splitID(s *splitter, parts []graph.Part) graph.SplitID {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%d|%d|%d|%s\n", s.by, s.q.MaxParts, s.q.MaxPackages, s.q.MaxWaves, strings.Join(s.q.Targets, ","))
	for _, part := range parts {
		fmt.Fprintf(&b, "%s|%v|%s\n", part.ID, part.Packages, strings.Join(part.Owns, ","))
	}
	return graph.SplitID(fsx.SHA256Bytes([]byte(b.String()))[:12])
}

func (idx *Index) buildSplit(ctx context.Context, q graph.Query) (*splitter, graph.Split, []string, error) {
	s, unresolved, err := idx.newSplitter(ctx, q)
	if err != nil {
		return nil, graph.Split{}, nil, err
	}
	units, waves := s.capWaves(s.assignWaves())
	parts, partOf := s.pack(units, waves)
	return s, s.finish(parts, partOf, waves), unresolved, nil
}

func (idx *Index) opSplit(ctx context.Context, q graph.Query, res *graph.Result) error {
	_, split, unresolved, err := idx.buildSplit(ctx, q)
	if err != nil {
		return err
	}
	res.Split, res.Unresolved = &split, unresolved
	return nil
}

const overlapEvidence = 5

// taskScope is one task's owned files and the package directories those files live in.
type taskScope struct {
	id    string
	files map[int64]string
	dirs  map[string]bool
}

type overlapKey struct{ from, to string }

// overlapSet keeps one row per directed task pair, preferring imports over calls over co_change.
type overlapSet struct {
	rows map[overlapKey]*graph.Overlap
}

func reasonRank(kind graph.EdgeKind) int {
	switch kind {
	case graph.EdgeImports:
		return 0
	case graph.EdgeCalls:
		return 1
	}
	return 2
}

func (o *overlapSet) add(from, to string, reason graph.EdgeKind, tier graph.Tier, evidence string) {
	if from == to {
		return
	}
	key := overlapKey{from, to}
	row := o.rows[key]
	if row == nil || reasonRank(reason) < reasonRank(row.Reason) {
		row = &graph.Overlap{FromTask: from, ToTask: to, Reason: reason, Tier: tier}
		o.rows[key] = row
	}
	if row.Reason != reason {
		return
	}
	if tier.Rank() > row.Tier.Rank() {
		row.Tier = tier
	}
	if len(row.Evidence) < overlapEvidence && !slices.Contains(row.Evidence, evidence) {
		row.Evidence = append(row.Evidence, evidence)
	}
}

func (o *overlapSet) linked(a, b string) bool {
	return o.rows[overlapKey{a, b}] != nil || o.rows[overlapKey{b, a}] != nil
}

// opOverlaps finds indirect dependencies between tasks that own disjoint paths.
func (idx *Index) opOverlaps(ctx context.Context, q graph.Query, res *graph.Result) error {
	files, err := idx.packageFiles(ctx, false)
	if err != nil {
		return err
	}
	var scopes []taskScope
	for _, task := range q.Tasks {
		scope, missing := expandOwns(task, files)
		for _, own := range missing {
			res.Unresolved = append(res.Unresolved, task.ID+": "+idx.unresolvedNote(ctx, own))
		}
		scopes = append(scopes, scope)
	}
	set := &overlapSet{rows: make(map[overlapKey]*graph.Overlap)}
	if err := idx.importOverlaps(ctx, q, scopes, set); err != nil {
		return err
	}
	if err := idx.callOverlaps(ctx, q, scopes, set); err != nil {
		return err
	}
	if err := idx.historyOverlaps(ctx, q, scopes, set); err != nil {
		return err
	}
	for _, row := range set.rows {
		res.Overlaps = append(res.Overlaps, *row)
	}
	slices.SortFunc(res.Overlaps, func(a, b graph.Overlap) int {
		return strings.Compare(a.FromTask+"\x00"+a.ToTask, b.FromTask+"\x00"+b.ToTask)
	})
	res.Overlaps, res.More = limitRows(res.Overlaps, q.Limit, res.More)
	return nil
}

// expandOwns resolves a task's paths and globs to files; a directory owns everything below it.
func expandOwns(task graph.TaskOwns, files map[string][]fileRow) (taskScope, []string) {
	scope := taskScope{id: task.ID, files: make(map[int64]string), dirs: make(map[string]bool)}
	var missing []string
	for _, raw := range task.Owns {
		own, found := cleanTarget(raw), false
		for dir, rows := range files {
			for _, row := range rows {
				owned := row.path == own || strings.HasPrefix(row.path, own+"/") || own == "." ||
					(hasGlob(own) && (layers.MatchGlob(own, row.path) || layers.MatchGlob(own, dir)))
				if owned {
					scope.files[row.id], scope.dirs[dir], found = row.path, true, true
				}
			}
		}
		if !found {
			missing = append(missing, raw)
		}
	}
	return scope, missing
}

// reachWithin lists package directories reachable from start in at most hops imports, with the path that got there.
func reachWithin(deps map[string][]string, start string, hops int) map[string]string {
	reached := map[string]string{start: "pkg:" + start}
	frontier := []string{start}
	for hop := 0; hop < hops && len(frontier) > 0; hop++ {
		var next []string
		for _, dir := range frontier {
			for _, dep := range deps[dir] {
				if _, seen := reached[dep]; !seen {
					reached[dep] = reached[dir] + " -> pkg:" + dep
					next = append(next, dep)
				}
			}
		}
		frontier = next
	}
	return reached
}

type importSite struct {
	file int64
	dir  string
	tier graph.Tier
}

// importOverlaps reports task B -> task A when a file of B imports, within depth hops, a package A owns files in.
func (idx *Index) importOverlaps(ctx context.Context, q graph.Query, scopes []taskScope, set *overlapSet) error {
	deps, err := idx.importGraph(ctx, q.Tests)
	if err != nil {
		return err
	}
	var sites []importSite
	err = queryRows(ctx, idx.db, `SELECT e.src, d.path, e.tier FROM edges e JOIN nodes d ON d.id = e.dst
		WHERE e.kind = 'imports' AND d.kind = 'package' AND d.origin = 'local' AND (? OR e.is_test = 0)`,
		[]any{boolInt(q.Tests)}, func(rows *sql.Rows) error {
			var s importSite
			err := rows.Scan(&s.file, &s.dir, &s.tier)
			sites = append(sites, s)
			return err
		})
	if err != nil {
		return err
	}
	// Depth 0 is the unset default of one hop; graph.Unbounded walks to the cap.
	hops := 0
	if q.Depth != 0 {
		hops = walkDepth(q.Depth) - 1
	}
	reach := make(map[string]map[string]string)
	for _, s := range sites {
		for _, from := range scopes {
			filePath, owned := from.files[s.file]
			if !owned {
				continue
			}
			if reach[s.dir] == nil {
				reach[s.dir] = reachWithin(deps, s.dir, hops)
			}
			for _, to := range scopes {
				set.addReached(from.id, to, s.tier, filePath, reach[s.dir])
			}
		}
	}
	return nil
}

func (o *overlapSet) addReached(from string, to taskScope, tier graph.Tier, filePath string, reached map[string]string) {
	for dir, via := range reached {
		if to.dirs[dir] {
			o.add(from, to.id, graph.EdgeImports, tier, filePath+" -> "+via)
		}
	}
}

type callSite struct {
	from, to string
	dstFile  int64
	tier     graph.Tier
}

// callOverlaps reports task B -> task A when a symbol in a file of B calls a symbol declared in a file of A.
func (idx *Index) callOverlaps(ctx context.Context, q graph.Query, scopes []taskScope, set *overlapSet) error {
	for _, from := range scopes {
		for file := range from.files {
			sites, err := idx.callSites(ctx, file, q.Tests)
			if err != nil {
				return err
			}
			for _, c := range sites {
				set.addCall(from.id, scopes, c, q.MinTier)
			}
		}
	}
	return nil
}

func (o *overlapSet) addCall(from string, scopes []taskScope, c callSite, minTier graph.Tier) {
	for _, to := range scopes {
		if _, owned := to.files[c.dstFile]; owned && c.tier.AtLeast(minTier) {
			o.add(from, to.id, graph.EdgeCalls, c.tier, c.from+" -> "+c.to)
		}
	}
}

func (idx *Index) callSites(ctx context.Context, file int64, tests bool) ([]callSite, error) {
	var sites []callSite
	err := queryRows(ctx, idx.db, `SELECT s.key, d.key, COALESCE(d.file, 0), e.tier FROM edges e
		JOIN nodes s ON s.id = e.src JOIN nodes d ON d.id = e.dst
		WHERE e.owner = ? AND e.kind = 'calls' AND d.kind = 'symbol' AND (? OR e.is_test = 0)`,
		[]any{file, boolInt(tests)}, func(rows *sql.Rows) error {
			var c callSite
			err := rows.Scan(&c.from, &c.to, &c.dstFile, &c.tier)
			sites = append(sites, c)
			return err
		})
	return sites, err
}

// historyOverlaps adds a co_change row only for task pairs no import or call already links; smaller task id first.
func (idx *Index) historyOverlaps(ctx context.Context, q graph.Query, scopes []taskScope, set *overlapSet) error {
	if q.NoHistory {
		return nil
	}
	var pairs [][2]int64
	err := queryRows(ctx, idx.db, "SELECT src, dst FROM edges WHERE kind = 'co_change'", nil, func(rows *sql.Rows) error {
		var pair [2]int64
		err := rows.Scan(&pair[0], &pair[1])
		pairs = append(pairs, pair)
		return err
	})
	if err != nil {
		return err
	}
	for _, pair := range pairs {
		for _, left := range scopes {
			for _, right := range scopes {
				set.addHistory(left, right, pair)
			}
		}
	}
	return nil
}

func (o *overlapSet) addHistory(left, right taskScope, pair [2]int64) {
	pathA, okA := left.files[pair[0]]
	pathB, okB := right.files[pair[1]]
	if !okA || !okB || left.id == right.id {
		return
	}
	from, to := min(left.id, right.id), max(left.id, right.id)
	if row := o.rows[overlapKey{from, to}]; o.linked(from, to) && (row == nil || row.Reason != graph.EdgeCoChange) {
		return
	}
	o.add(from, to, graph.EdgeCoChange, graph.TierInferred, pathA+" <-> "+pathB)
}
