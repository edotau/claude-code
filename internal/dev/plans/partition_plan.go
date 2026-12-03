package plans

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/dev/codegraph"
	"github.com/edotau/claude-code/internal/dev/review/planlint"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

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

// PlanPartitionOpts tunes graph-aware plan partitioning.
type PlanPartitionOpts struct {
	GroupIndirect bool // merge indirectly overlapping tasks into one lane instead of only ordering their waves
}

// PartitionPlanGraph runs PartitionPlan, annotates 1-hop codegraph overlaps, and orders waves on acyclic edges.
func PartitionPlanGraph(file, repoRoot string, opts PlanPartitionOpts) (PlanPartition, error) {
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
	r.applyIndirectOverlaps(overlaps, blocked, opts.GroupIndirect)
	return r, nil
}

func (r *PlanPartition) applyIndirectOverlaps(overlaps []codegraph.IndirectOverlap, blocked map[string][]string, group bool) {
	laneOf := r.partitionLaneIDs()
	for _, ov := range overlaps {
		if laneOf[ov.FromTask] == laneOf[ov.ToTask] || isSerializedByBlocker(blocked, ov.FromTask, ov.ToTask) {
			continue
		}
		r.Indirect = append(r.Indirect, ov)
	}
	if len(r.Indirect) == 0 {
		return
	}
	if group {
		r.mergeIndirectLanes(r.Indirect)
		r.Waves, _ = r.partitionScheduleWith(r.partitionLaneIDs(), nil)
		r.Notes = append(r.Notes, fmt.Sprintf("codegraph merged %d indirect overlap pair(s) into shared lanes (--group-indirect).", len(r.Indirect)))
		return
	}
	extra, edges := acyclicIndirectDeps(blocked, r.Indirect)
	if len(edges) == 0 {
		return
	}
	r.Waves, _ = r.partitionScheduleWith(laneOf, extra)
	r.Notes = append(r.Notes, fmt.Sprintf("codegraph serialized %d cross-lane wave edge(s): %s.", len(edges), strings.Join(edges, ", ")))
}

func acyclicIndirectDeps(blocked map[string][]string, indirect []codegraph.IndirectOverlap) (map[string][]string, []string) {
	combined := make(map[string][]string, len(blocked))
	for k, v := range blocked {
		combined[k] = slices.Clone(v)
	}
	extra := map[string][]string{}
	var edges []string
	for _, ov := range indirect {
		// Adding ov.ToTask -> ov.FromTask creates a cycle iff ov.FromTask already depends on ov.ToTask.
		if hasBlockerPath(combined, ov.FromTask, ov.ToTask) || slices.Contains(combined[ov.ToTask], ov.FromTask) {
			continue
		}
		combined[ov.ToTask] = append(combined[ov.ToTask], ov.FromTask)
		extra[ov.ToTask] = append(extra[ov.ToTask], ov.FromTask)
		edges = append(edges, ov.FromTask+" -> "+ov.ToTask)
	}
	return extra, edges
}

func (r *PlanPartition) mergeIndirectLanes(indirect []codegraph.IndirectOverlap) {
	laneIdx := map[string]int{}
	for i, lane := range r.Lanes {
		for _, id := range lane.Tasks {
			laneIdx[id] = i
		}
	}
	parent := make([]int, len(r.Lanes))
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for _, ov := range indirect {
		a, okA := laneIdx[ov.FromTask]
		b, okB := laneIdx[ov.ToTask]
		if !okA || !okB {
			continue
		}
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[max(ra, rb)] = min(ra, rb)
		}
	}
	r.rebuildMergedLanes(parent, find)
}

func (r *PlanPartition) rebuildMergedLanes(parent []int, find func(int) int) {
	merged := map[int]*PlanLane{}
	var order []int
	for i, lane := range r.Lanes {
		root := find(i)
		dst := merged[root]
		if dst == nil {
			cp := PlanLane{ID: lane.ID}
			merged[root] = &cp
			dst = &cp
			order = append(order, root)
		}
		dst.Tasks = append(dst.Tasks, lane.Tasks...)
		dst.Owns = append(dst.Owns, lane.Owns...)
		dst.Table = append(dst.Table, lane.Table...)
	}
	r.Lanes = make([]PlanLane, 0, len(order))
	for _, root := range order {
		l := merged[root]
		slices.SortFunc(l.Tasks, partitionIDCompare)
		l.Tasks = slices.Compact(l.Tasks)
		slices.Sort(l.Owns)
		l.Owns = slices.Compact(l.Owns)
		slices.Sort(l.Table)
		l.Table = slices.Compact(l.Table)
		r.Lanes = append(r.Lanes, *l)
	}
	r.Collectors = nil
	r.partitionCollectors()
}

// openTaskOwns returns unheld open tasks' owns (a held peer would strand inferred edges) and open Blocked by lists.
func (r PlanPartition) openTaskOwns() ([]codegraph.TaskOwns, map[string][]string) {
	var openTasks []codegraph.TaskOwns
	blocked := map[string][]string{}
	for _, t := range r.Tasks {
		if !t.Done {
			if r.Held[t.ID] == "" {
				openTasks = append(openTasks, codegraph.TaskOwns{ID: t.ID, Owns: t.Owns})
			}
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

func partitionDepsDone(t WaveTask, done map[string]bool, extra []string) bool {
	if slices.ContainsFunc(t.BlockedBy, func(id string) bool { return !done[id] }) {
		return false
	}
	return !slices.ContainsFunc(extra, func(id string) bool { return !done[id] })
}

func (r *PlanPartition) partitionEligible(t WaveTask, done map[string]bool, extra []string) bool {
	return !t.Done && !done[t.ID] && r.Held[t.ID] == "" && partitionDepsDone(t, done, extra)
}

// partitionSchedule is Kahn's algorithm; a nil lane map computes the dependency graph without ownership edges.
func (r *PlanPartition) partitionSchedule(laneOf map[string]string) ([][]string, map[string]bool) {
	return r.partitionScheduleWith(laneOf, nil)
}

func (r *PlanPartition) partitionScheduleWith(laneOf map[string]string, extraDeps map[string][]string) ([][]string, map[string]bool) {
	var waves [][]string
	done := map[string]bool{}
	for {
		var wave []string
		busy := map[string]bool{}
		for _, t := range r.Tasks {
			lane := cmp.Or(laneOf[t.ID], t.ID)
			if busy[lane] || !r.partitionEligible(t, done, extraDeps[t.ID]) {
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

// RenderViz renders a plan's lanes, tasks, explicit blockers, and indirect codegraph overlaps.
func (r PlanPartition) RenderViz(format string) (string, error) {
	laneOf := r.partitionLaneIDs()
	nodes := make([]codegraph.VizNode, 0, len(r.Tasks))
	var edges []codegraph.VizEdge
	for _, t := range r.Tasks {
		sub := fmt.Sprintf("%d owns", len(t.Owns))
		if t.Done {
			sub = "done · " + sub
		} else if r.Held[t.ID] != "" {
			sub = "held · " + sub
		}
		nodes = append(nodes, codegraph.VizNode{
			ID: t.ID, Label: t.ID, Group: cmp.Or(laneOf[t.ID], "unassigned"), Subtitle: sub, Details: t.Owns,
		})
		for _, dep := range t.BlockedBy {
			edges = append(edges, codegraph.VizEdge{From: dep, To: t.ID, Label: "blocks", Weight: 2})
		}
	}
	for _, ov := range r.Indirect {
		edges = append(edges, codegraph.VizEdge{
			From: ov.FromTask, To: ov.ToTask, Label: fmt.Sprintf("%s (%d)", ov.Reason, len(ov.Files)), Weight: len(ov.Files), Dashed: true,
		})
	}
	summary := fmt.Sprintf("%d tasks · %d lanes · %d waves · %d indirect overlaps", len(r.Tasks), len(r.Lanes), len(r.Waves), len(r.Indirect))
	return codegraph.RenderViz(codegraph.VizGraph{Title: filepath.Base(r.Path), Summary: summary, Nodes: nodes, Edges: edges}, format)
}
