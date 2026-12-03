package codegraph

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
)

// PartitionOpts configures graph-based worktree partitioning bounds.
type PartitionOpts struct {
	MinParts     int
	MaxParts     int
	MaxPackages  int
	HubThreshold int
	IsolateHubs  bool
}

// Part is one disjoint partition of files produced by Graph.Partition.
type Part struct {
	Root       string   `json:"root"`
	Files      []string `json:"files"`
	Packages   int      `json:"packages"`
	IntraEdges int      `json:"intra_edges,omitempty"` // internal import edges staying inside this partition
	Wave       int      `json:"wave,omitempty"`        // 1 = foundation hub wave, 2 = downstream wave; 0 when single-wave
	IsHub      bool     `json:"hub,omitempty"`         // true when this partition isolates high-fan-in hubs
	Callers    []string `json:"callers,omitempty"`     // external importing package dirs outside this partition
}

// PartEdge summarizes directed import edges between two distinct partitions in CutResult.Parts.
type PartEdge struct {
	From  int  `json:"from"`
	To    int  `json:"to"`
	Count int  `json:"count"`
	IsHub bool `json:"hub,omitempty"`
}

// CutResult is the output of Graph.Partition along with coupling metrics.
type CutResult struct {
	Parts            []Part     `json:"parts"`
	Edges            []PartEdge `json:"edges,omitempty"`
	IntraEdges       int        `json:"intra_edges"`
	CrossEdges       int        `json:"cross_edges"`
	NonHubIntraEdges int        `json:"non_hub_intra_edges"`
	NonHubCrossEdges int        `json:"non_hub_cross_edges"`
	Hubs             []string   `json:"hubs,omitempty"`
}

// Impact describes one file or package reachable in a BlastRadius query.
type Impact struct {
	Path   string `json:"path"`
	Dir    string `json:"dir"`
	Depth  int    `json:"depth"`
	Reason string `json:"reason"`
	Via    string `json:"via"`
}

// TaskOwns pairs a plan task ID with its declared owned paths for indirect overlap checks.
type TaskOwns struct {
	ID   string
	Owns []string
}

// IndirectOverlap flags a semantic/dependency link between two tasks whose Owns do not literally intersect.
type IndirectOverlap struct {
	FromTask string   `json:"from_task"`
	ToTask   string   `json:"to_task"`
	Reason   string   `json:"reason"`
	Files    []string `json:"files"`
}

type unitGraph struct {
	units     []string
	unitIdx   map[string]int
	dirToUnit map[string]int
	unitFiles map[string][]string
	rawW      []map[int]float64
	effW      []map[int]float64
	rawImps   [][2]int
	hubs      map[int]bool
}

type waveCluster struct {
	units []int
	wave  int
	isHub bool
}

// Partition clusters files at directory/package granularity to minimize cross-partition dependency edges.
func (g *Graph) Partition(ctx context.Context, files []string, opts PartitionOpts) (CutResult, error) {
	opts = normalizeOpts(opts)
	ug, err := g.buildUnitGraph(ctx, files, opts.HubThreshold)
	if err != nil {
		return CutResult{}, fmt.Errorf("%w partition: %w", ErrRuntime, err)
	}
	if len(ug.units) == 0 {
		return CutResult{}, nil
	}
	var wcs []waveCluster
	if len(ug.units) == 1 {
		wcs = []waveCluster{{units: []int{0}}}
	} else if opts.IsolateHubs && len(ug.hubs) > 0 && len(ug.hubs) < len(ug.units) {
		wcs = partitionWithIsolatedHubs(ug, opts)
	} else {
		all := make([]int, len(ug.units))
		for i := range all {
			all[i] = i
		}
		for _, c := range clusterUnits(ug, all, opts) {
			wcs = append(wcs, waveCluster{units: c})
		}
	}
	res := ug.finalize(wcs)
	if err := g.attachPartCallers(ctx, res.Parts); err != nil {
		return CutResult{}, fmt.Errorf("%w partition callers: %w", ErrRuntime, err)
	}
	return res, nil
}

func partitionWithIsolatedHubs(ug *unitGraph, opts PartitionOpts) []waveCluster {
	var hubUnits, restUnits []int
	for i := range ug.units {
		if ug.hubs[i] {
			hubUnits = append(hubUnits, i)
		} else {
			restUnits = append(restUnits, i)
		}
	}
	hubParts := max(1, (len(hubUnits)+opts.MaxPackages-1)/opts.MaxPackages)
	hubOpts := PartitionOpts{MinParts: hubParts, MaxParts: hubParts, MaxPackages: opts.MaxPackages}
	var out []waveCluster
	for _, c := range clusterUnits(ug, hubUnits, hubOpts) {
		out = append(out, waveCluster{units: c, wave: 1, isHub: true})
	}
	restOpts := opts
	restOpts.MinParts = max(1, opts.MinParts-len(out))
	restOpts.MaxParts = max(1, opts.MaxParts-len(out))
	for _, c := range clusterUnits(ug, restUnits, restOpts) {
		out = append(out, waveCluster{units: c, wave: 2})
	}
	return out
}

func clusterUnits(ug *unitGraph, unitIDs []int, opts PartitionOpts) [][]int {
	if len(unitIDs) <= 1 {
		if len(unitIDs) == 0 {
			return nil
		}
		return [][]int{slices.Clone(unitIDs)}
	}
	minNeeded := (len(unitIDs) + opts.MaxPackages - 1) / opts.MaxPackages
	floorParts := max(minNeeded, min(opts.MinParts, max(2, len(unitIDs)/2)))
	ceilParts := max(opts.MaxParts, minNeeded)
	clusters := make([][]int, len(unitIDs))
	for i, u := range unitIDs {
		clusters[i] = []int{u}
	}
	clusters = mergeByAffinity(ug, clusters, floorParts, opts.MaxPackages)
	clusters = refineBoundaries(ug, clusters, opts.MaxPackages)
	return packStragglers(ug, clusters, ceilParts, opts.MaxPackages)
}

func normalizeOpts(o PartitionOpts) PartitionOpts {
	if o.MinParts <= 0 {
		o.MinParts = 3
	}
	if o.MaxParts <= 0 {
		o.MaxParts = 5
	}
	if o.MaxPackages <= 0 {
		o.MaxPackages = 15
	}
	return o
}

func (g *Graph) buildUnitGraph(ctx context.Context, files []string, hubThresh int) (*unitGraph, error) {
	unitFiles, dirMap := collapseNonCodeUnits(files)
	units := slices.Sorted(maps.Keys(unitFiles))
	unitIdx := make(map[string]int, len(units))
	for i, u := range units {
		slices.Sort(unitFiles[u])
		unitIdx[u] = i
	}
	dirToUnit := make(map[string]int, len(dirMap))
	for rawDir, target := range dirMap {
		dirToUnit[rawDir] = unitIdx[target]
	}
	ug := &unitGraph{
		units:     units,
		unitIdx:   unitIdx,
		dirToUnit: dirToUnit,
		unitFiles: unitFiles,
		rawW:      make([]map[int]float64, len(units)),
		effW:      make([]map[int]float64, len(units)),
		hubs:      map[int]bool{},
	}
	for i := range units {
		ug.rawW[i] = map[int]float64{}
		ug.effW[i] = map[int]float64{}
	}
	inDeg := make([]map[int]bool, len(units))
	for i := range inDeg {
		inDeg[i] = map[int]bool{}
	}
	if err := g.loadASTEdges(ctx, ug, inDeg); err != nil {
		return nil, err
	}
	if err := g.loadCochangeEdges(ctx, ug); err != nil {
		return nil, err
	}
	ug.applyHubDamping(inDeg, hubThresh)
	return ug, nil
}

// collapseNonCodeUnits folds non-code subdirectories into their nearest ancestor directory present in the input.
func collapseNonCodeUnits(files []string) (unitFiles map[string][]string, dirMap map[string]string) {
	rawDirs := map[string][]string{}
	fileSet := make(map[string]bool, len(files))
	for _, f := range files {
		f = path.Clean(f)
		if fileSet[f] {
			continue
		}
		fileSet[f] = true
		d := path.Dir(f)
		rawDirs[d] = append(rawDirs[d], f)
	}
	hasCode := map[string]bool{}
	anyCode := false
	for d, fs := range rawDirs {
		if slices.ContainsFunc(fs, isCodeExt) {
			hasCode[d] = true
			anyCode = true
		}
	}
	unitFiles = map[string][]string{}
	dirMap = make(map[string]string, len(rawDirs))
	for d, fs := range rawDirs {
		target := d
		if anyCode && !hasCode[d] {
			target = nonCodeAnchor(d, rawDirs)
		}
		dirMap[d] = target
		unitFiles[target] = append(unitFiles[target], fs...)
	}
	return unitFiles, dirMap
}

func nonCodeAnchor(d string, rawDirs map[string][]string) string {
	for cur := path.Dir(d); cur != "." && cur != "/"; cur = path.Dir(cur) {
		if _, ok := rawDirs[cur]; ok {
			return cur
		}
	}
	return d
}

func isCodeExt(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".rs", ".java", ".kt", ".c", ".cc", ".cpp", ".h", ".proto", ".sh", ".rb", ".swift", ".cs", ".sql":
		return true
	}
	return false
}

func (g *Graph) loadASTEdges(ctx context.Context, ug *unitGraph, inDeg []map[int]bool) error {
	rows, err := g.db.QueryContext(ctx, `SELECT src_file, dst_pkg, kind, weight FROM edges WHERE kind IN (?, ?, ?)`,
		edgeImport, edgeTestImp, edgeSymRef)
	if err != nil {
		return err
	}
	defer rows.Close()
	pairCap := map[[2]int]float64{}
	for rows.Next() {
		var srcFile, dstPkg, kind string
		var w float64
		if err := rows.Scan(&srcFile, &dstPkg, &kind, &w); err != nil {
			return err
		}
		u, okU := ug.unitIdx[path.Dir(srcFile)]
		v, okV := ug.unitIdx[dstPkg]
		if !okU || !okV || u == v {
			continue
		}
		if kind == edgeImport {
			ug.rawImps = append(ug.rawImps, [2]int{u, v})
			inDeg[v][u] = true
		}
		key := orderedPair(u, v)
		if pairCap[key] >= 12.0 {
			continue
		}
		add := min(w, 12.0-pairCap[key])
		pairCap[key] += add
		ug.addWeight(u, v, add)
	}
	return rows.Err()
}

func (g *Graph) loadCochangeEdges(ctx context.Context, ug *unitGraph) error {
	rows, err := g.db.QueryContext(ctx, `SELECT file_a, file_b, count FROM cochange`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a, b string
		var n int
		if err := rows.Scan(&a, &b, &n); err != nil {
			return err
		}
		u, okU := ug.dirToUnit[path.Dir(a)]
		v, okV := ug.dirToUnit[path.Dir(b)]
		if !okU || !okV || u == v {
			continue
		}
		ug.addWeight(u, v, min(float64(n), 5.0)*0.6)
	}
	return rows.Err()
}

func (ug *unitGraph) addWeight(u, v int, w float64) {
	ug.rawW[u][v] += w
	ug.rawW[v][u] += w
}

func (ug *unitGraph) applyHubDamping(inDeg []map[int]bool, hubThresh int) {
	if hubThresh <= 0 {
		hubThresh = max(6, len(ug.units)/6)
	}
	deg := make([]float64, len(ug.units))
	for u := range ug.units {
		if len(inDeg[u]) >= hubThresh {
			ug.hubs[u] = true
		}
		for _, v := range slices.Sorted(maps.Keys(ug.rawW[u])) {
			deg[u] += ug.rawW[u][v]
		}
	}
	for u := range ug.units {
		for v, w := range ug.rawW[u] {
			ew := w / math.Sqrt(max(deg[u], 1)*max(deg[v], 1))
			if ug.hubs[u] || ug.hubs[v] {
				ew *= 0.15
			}
			ug.effW[u][v] = ew
		}
	}
}

func orderedPair(a, b int) [2]int {
	if a > b {
		return [2]int{b, a}
	}
	return [2]int{a, b}
}

func mergeByAffinity(ug *unitGraph, clusters [][]int, targetParts, maxPkgs int) [][]int {
	n := len(clusters)
	alive := make([]bool, n)
	adj := initClusterAdj(ug, clusters)
	for i := range n {
		alive[i] = true
	}
	for remaining := n; remaining > targetParts; remaining-- {
		bestI, bestJ := bestMergePair(clusters, alive, adj, maxPkgs)
		if bestI < 0 {
			break
		}
		mergeClusterPair(clusters, alive, adj, bestI, bestJ)
	}
	out := make([][]int, 0, targetParts)
	for i, c := range clusters {
		if alive[i] {
			out = append(out, c)
		}
	}
	return out
}

func initClusterAdj(ug *unitGraph, clusters [][]int) []map[int]float64 {
	unitCluster := make(map[int]int, len(clusters))
	for ci, c := range clusters {
		for _, u := range c {
			unitCluster[u] = ci
		}
	}
	adj := make([]map[int]float64, len(clusters))
	for ci, c := range clusters {
		adj[ci] = map[int]float64{}
		for _, u := range c {
			for _, v := range slices.Sorted(maps.Keys(ug.effW[u])) {
				if cj, ok := unitCluster[v]; ok && cj != ci {
					adj[ci][cj] += ug.effW[u][v]
				}
			}
		}
	}
	return adj
}

func betterPair(sc, bestScore float64, i, j, bestI, bestJ int) bool {
	if sc != bestScore {
		return sc > bestScore
	}
	return bestI >= 0 && (i < bestI || (i == bestI && j < bestJ))
}

func bestMergePair(clusters [][]int, alive []bool, adj []map[int]float64, maxPkgs int) (int, int) {
	bestI, bestJ, bestScore := -1, -1, 0.0
	for i, edges := range adj {
		if !alive[i] {
			continue
		}
		for j, w := range edges {
			total := len(clusters[i]) + len(clusters[j])
			if j <= i || !alive[j] || total > maxPkgs {
				continue
			}
			if sc := w / float64(total); betterPair(sc, bestScore, i, j, bestI, bestJ) {
				bestI, bestJ, bestScore = i, j, sc
			}
		}
	}
	return bestI, bestJ
}

func mergeClusterPair(clusters [][]int, alive []bool, adj []map[int]float64, dst, src int) {
	clusters[dst] = append(clusters[dst], clusters[src]...)
	alive[src] = false
	delete(adj[dst], src)
	for _, nb := range slices.Sorted(maps.Keys(adj[src])) {
		w := adj[src][nb]
		delete(adj[nb], src)
		if nb != dst && alive[nb] {
			adj[dst][nb] += w
			adj[nb][dst] += w
		}
	}
	adj[src] = nil
}

func refineBoundaries(ug *unitGraph, clusters [][]int, maxPkgs int) [][]int {
	if len(clusters) < 2 {
		return clusters
	}
	owner, sizes := clusterMembership(len(ug.units), clusters)
	for range 4 {
		if !refinePass(ug, owner, sizes, maxPkgs) {
			break
		}
	}
	rebuilt := make([][]int, len(clusters))
	for u, ci := range owner {
		if ci >= 0 {
			rebuilt[ci] = append(rebuilt[ci], u)
		}
	}
	return slices.DeleteFunc(rebuilt, func(c []int) bool { return len(c) == 0 })
}

func clusterMembership(numUnits int, clusters [][]int) (owner, sizes []int) {
	owner, sizes = make([]int, numUnits), make([]int, len(clusters))
	for i := range owner {
		owner[i] = -1
	}
	for ci, c := range clusters {
		sizes[ci] = len(c)
		for _, u := range c {
			owner[u] = ci
		}
	}
	return owner, sizes
}

func refinePass(ug *unitGraph, owner, sizes []int, maxPkgs int) bool {
	moved := false
	for u := range ug.units {
		cur := owner[u]
		if cur < 0 || sizes[cur] <= 1 {
			continue
		}
		if bestC := bestClusterMove(ug.effW[u], owner, sizes, cur, maxPkgs); bestC != cur {
			sizes[cur]--
			sizes[bestC]++
			owner[u] = bestC
			moved = true
		}
	}
	return moved
}

func bestClusterMove(neighbors map[int]float64, owner, sizes []int, cur, maxPkgs int) int {
	scores := map[int]float64{}
	for _, v := range slices.Sorted(maps.Keys(neighbors)) {
		if ci := owner[v]; ci >= 0 {
			scores[ci] += neighbors[v]
		}
	}
	bestC, bestGain := cur, 1e-9
	for ci, sz := range sizes {
		if ci == cur || sz >= maxPkgs {
			continue
		}
		if gain := scores[ci] - scores[cur]; gain > bestGain {
			bestC, bestGain = ci, gain
		}
	}
	return bestC
}

// prefixDepthWeight makes shared-prefix depth dominate combined cluster size when packing.
const prefixDepthWeight = 1000

func packStragglers(ug *unitGraph, clusters [][]int, targetParts, maxPkgs int) [][]int {
	for len(clusters) > targetParts {
		bestI, bestJ, bestKey := -1, -1, -1
		for i := range clusters {
			for j := i + 1; j < len(clusters); j++ {
				total := len(clusters[i]) + len(clusters[j])
				if total > maxPkgs {
					continue
				}
				// Prefer shared parent directory prefix, then smallest combined cluster.
				key := sharedPrefixDepth(ug.units[clusters[i][0]], ug.units[clusters[j][0]])*prefixDepthWeight - total
				if bestI < 0 || key > bestKey {
					bestI, bestJ, bestKey = i, j, key
				}
			}
		}
		if bestI < 0 {
			if !canDissolve(clusters, targetParts, maxPkgs) {
				break
			}
			clusters = dissolveSmallest(ug, clusters, maxPkgs)
			continue
		}
		clusters[bestI] = append(clusters[bestI], clusters[bestJ]...)
		clusters = slices.Delete(clusters, bestJ, bestJ+1)
	}
	return clusters
}

// canDissolve reports whether every unit still fits targetParts clusters of maxPkgs when no pair can merge whole.
func canDissolve(clusters [][]int, targetParts, maxPkgs int) bool {
	total := 0
	for _, c := range clusters {
		total += len(c)
	}
	return len(clusters) > targetParts && total <= targetParts*maxPkgs
}

// dissolveSmallest moves the smallest cluster's units one at a time into the room-having cluster of best affinity.
func dissolveSmallest(ug *unitGraph, clusters [][]int, maxPkgs int) [][]int {
	small := 0
	for i, c := range clusters {
		if len(c) < len(clusters[small]) {
			small = i
		}
	}
	units := slices.Sorted(slices.Values(clusters[small]))
	clusters = slices.Delete(clusters, small, small+1)
	for _, u := range units {
		best := bestRoomCluster(ug, clusters, u, maxPkgs) // canDissolve guarantees some cluster has room
		clusters[best] = append(clusters[best], u)
	}
	return clusters
}

// bestRoomCluster picks the cluster under maxPkgs with the highest edge weight to u (ties: smaller, then lower index).
func bestRoomCluster(ug *unitGraph, clusters [][]int, u, maxPkgs int) int {
	best, bestW := -1, -1.0
	for ci, c := range clusters {
		if len(c) >= maxPkgs {
			continue
		}
		w := 0.0
		for _, v := range c {
			w += ug.effW[u][v]
		}
		if best < 0 || w > bestW || (w == bestW && len(c) < len(clusters[best])) {
			best, bestW = ci, w
		}
	}
	return best
}

func sharedPrefixDepth(a, b string) int {
	pa, pb := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < min(len(pa), len(pb)) && pa[n] == pb[n] {
		n++
	}
	return n
}

func (ug *unitGraph) finalize(clusters []waveCluster) CutResult {
	type builtPart struct {
		part  Part
		units []int
	}
	built := make([]builtPart, 0, len(clusters))
	for _, wc := range clusters {
		c := slices.Clone(wc.units)
		slices.Sort(c)
		var dirs, files []string
		for _, u := range c {
			dirs = append(dirs, ug.units[u])
			files = append(files, ug.unitFiles[ug.units[u]]...)
		}
		slices.Sort(files)
		built = append(built, builtPart{
			part:  Part{Root: clusterLabel(dirs, ug.unitFiles), Files: files, Packages: len(c), Wave: wc.wave, IsHub: wc.isHub},
			units: c,
		})
	}
	slices.SortFunc(built, func(a, b builtPart) int {
		return cmp.Or(cmp.Compare(a.part.Wave, b.part.Wave), strings.Compare(a.part.Root, b.part.Root), cmp.Compare(len(b.part.Files), len(a.part.Files)))
	})
	owner := make([]int, len(ug.units))
	parts := make([]Part, len(built))
	for ci, bp := range built {
		parts[ci] = bp.part
		for _, u := range bp.units {
			owner[u] = ci
		}
	}
	res := CutResult{Parts: parts}
	for u := range ug.hubs {
		res.Hubs = append(res.Hubs, ug.units[u])
	}
	slices.Sort(res.Hubs)
	ug.tallyCutEdges(&res, owner)
	return res
}

func (ug *unitGraph) tallyCutEdges(res *CutResult, owner []int) {
	type edgeKey struct {
		from, to int
		isHub    bool
	}
	counts := map[edgeKey]int{}
	for _, e := range ug.rawImps {
		isHub := ug.hubs[e[0]] || ug.hubs[e[1]]
		srcP, dstP := owner[e[0]], owner[e[1]]
		if srcP == dstP {
			res.IntraEdges++
			res.Parts[srcP].IntraEdges++
			if !isHub {
				res.NonHubIntraEdges++
			}
			continue
		}
		res.CrossEdges++
		if !isHub {
			res.NonHubCrossEdges++
		}
		counts[edgeKey{from: srcP, to: dstP, isHub: isHub}]++
	}
	for k, n := range counts {
		res.Edges = append(res.Edges, PartEdge{From: k.from, To: k.to, Count: n, IsHub: k.isHub})
	}
	slices.SortFunc(res.Edges, func(a, b PartEdge) int {
		return cmp.Or(boolCmp(a.IsHub, b.IsHub), cmp.Compare(b.Count, a.Count), cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
	})
}

func boolCmp(a, b bool) int {
	if a == b {
		return 0
	}
	if !a {
		return -1
	}
	return 1
}

func (g *Graph) attachPartCallers(ctx context.Context, parts []Part) error {
	if len(parts) == 0 {
		return nil
	}
	rows, err := g.db.QueryContext(ctx, `SELECT src_file, dst_pkg FROM edges WHERE kind = ?`, edgeImport)
	if err != nil {
		return err
	}
	defer rows.Close()
	rev := map[string][]string{}
	for rows.Next() {
		var srcFile, dstPkg string
		if err := rows.Scan(&srcFile, &dstPkg); err != nil {
			return err
		}
		rev[dstPkg] = append(rev[dstPkg], path.Dir(srcFile))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range parts {
		parts[i].Callers = externalCallers(parts[i].Files, rev)
	}
	return nil
}

func externalCallers(files []string, rev map[string][]string) []string {
	owned := map[string]bool{}
	for _, f := range files {
		owned[path.Dir(f)] = true
	}
	var callers []string
	for d := range owned {
		for _, srcDir := range rev[d] {
			if !owned[srcDir] {
				callers = append(callers, srcDir)
			}
		}
	}
	return dedupStrings(callers)
}

func clusterLabel(dirs []string, unitFiles map[string][]string) string {
	if len(dirs) == 1 {
		return dirs[0]
	}
	anc := commonDir(dirs)
	if anc != "." && anc != "internal" {
		return anc
	}
	best, bestN := dirs[0], len(unitFiles[dirs[0]])
	for _, d := range dirs[1:] {
		if n := len(unitFiles[d]); n > bestN {
			best, bestN = d, n
		}
	}
	return best
}

func commonDir(dirs []string) string {
	root := dirs[0]
	for _, d := range dirs[1:] {
		for root != "." && d != root && !strings.HasPrefix(d, root+"/") {
			root = path.Dir(root)
		}
	}
	return root
}

// BlastRadius returns files/packages impacted within depth hops of seeds via reverse imports and co-change.
func (g *Graph) BlastRadius(ctx context.Context, seeds []string, depth int) ([]Impact, error) {
	revImp, coMap, indexed, err := g.loadBlastInputs(ctx)
	if err != nil {
		return nil, err
	}
	return blastFrom(parseOwnSpec(seeds, indexed), depth, revImp, coMap), nil
}

// loadBlastInputs reads reverse imports, co-change and indexed files; a database error wraps ErrRuntime.
func (g *Graph) loadBlastInputs(ctx context.Context) (revImp, coMap map[string][]string, indexed []string, err error) {
	if revImp, err = g.loadReverseImports(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("%w reverse imports: %w", ErrRuntime, err)
	}
	if coMap, err = g.loadCochangeMap(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("%w cochange: %w", ErrRuntime, err)
	}
	if indexed, err = g.loadIndexedFiles(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("%w indexed files: %w", ErrRuntime, err)
	}
	return revImp, coMap, indexed, nil
}

type ownSpec struct {
	exactFiles map[string]bool
	exactDirs  map[string]bool
	prefixes   []string
	seedFiles  map[string]bool
	seedDirs   map[string]bool
}

func (s ownSpec) matches(file, dir string) bool {
	if s.exactFiles[file] || s.exactDirs[dir] {
		return true
	}
	for _, pref := range s.prefixes {
		if file == pref || strings.HasPrefix(file, pref+"/") {
			return true
		}
	}
	return false
}

func parseOwnSpec(owns, indexed []string) ownSpec {
	s := ownSpec{
		exactFiles: map[string]bool{},
		exactDirs:  map[string]bool{},
		seedFiles:  map[string]bool{},
		seedDirs:   map[string]bool{},
	}
	knownFiles, knownDirs := indexedSets(indexed)
	for _, raw := range owns {
		isGlob := strings.HasSuffix(raw, "/**") || strings.HasSuffix(raw, "/*")
		clean := strings.TrimSuffix(path.Clean(strings.TrimSuffix(strings.TrimSuffix(raw, "/**"), "/*")), "/")
		if clean == "" || clean == "." || strings.EqualFold(clean, "none") {
			continue
		}
		s.addOwn(clean, isGlob || knownDirs[clean], knownFiles[clean] || path.Ext(clean) != "")
	}
	expandOwnSeeds(&s, indexed)
	return s
}

// addOwn files clean as a dir prefix (isDir), an exact file (isFile) or, failing both, an exact non-recursive dir.
func (s *ownSpec) addOwn(clean string, isDir, isFile bool) {
	switch {
	case isDir:
		s.prefixes = append(s.prefixes, clean)
		s.seedDirs[clean] = true
	case isFile:
		s.exactFiles[clean] = true
		s.seedFiles[clean] = true
		if strings.HasSuffix(clean, ".go") {
			s.seedDirs[path.Dir(clean)] = true
		}
	default:
		s.exactDirs[clean] = true
		s.seedDirs[clean] = true
	}
}

func indexedSets(indexed []string) (files, dirs map[string]bool) {
	files, dirs = make(map[string]bool, len(indexed)), map[string]bool{}
	for _, f := range indexed {
		files[f] = true
		for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
			if dirs[d] {
				break
			}
			dirs[d] = true
		}
	}
	return files, dirs
}

func expandOwnSeeds(s *ownSpec, indexed []string) {
	if len(s.prefixes) == 0 && len(s.exactDirs) == 0 {
		return
	}
	for _, f := range indexed {
		d := path.Dir(f)
		if s.matches(f, d) {
			s.seedFiles[f] = true
			s.seedDirs[d] = true
		}
	}
}

func blastFrom(spec ownSpec, depth int, revImp, coMap map[string][]string) []Impact {
	if depth <= 0 {
		depth = 1
	}
	if len(spec.seedFiles) == 0 && len(spec.seedDirs) == 0 {
		return nil
	}
	seenDir := maps.Clone(spec.seedDirs)
	seenFile := maps.Clone(spec.seedFiles)
	frontierDirs := slices.Sorted(maps.Keys(spec.seedDirs))
	frontierFiles := slices.Sorted(maps.Keys(spec.seedFiles))
	var out []Impact
	for hop := 1; hop <= depth; hop++ {
		var hopOut []Impact
		frontierDirs, frontierFiles, hopOut = expandBlastHop(hop, frontierDirs, frontierFiles, spec, seenDir, seenFile, revImp, coMap)
		out = append(out, hopOut...)
		if len(frontierDirs) == 0 && len(frontierFiles) == 0 {
			break
		}
	}
	slices.SortFunc(out, func(a, b Impact) int {
		return cmp.Or(cmp.Compare(a.Depth, b.Depth), strings.Compare(a.Path, b.Path))
	})
	return out
}

func expandBlastHop(hop int, fDirs, fFiles []string, spec ownSpec, seenDir, seenFile map[string]bool, revImp, coMap map[string][]string) (nextDirs, nextFiles []string, out []Impact) {
	add := func(file, reason, via string) {
		dir := path.Dir(file)
		if seenFile[file] || spec.matches(file, dir) {
			return
		}
		seenFile[file] = true
		out = append(out, Impact{Path: file, Dir: dir, Depth: hop, Reason: reason, Via: via})
		nextFiles = append(nextFiles, file)
		if !seenDir[dir] {
			seenDir[dir] = true
			nextDirs = append(nextDirs, dir)
		}
	}
	for _, d := range fDirs {
		for _, src := range revImp[d] {
			add(src, "imports", d)
		}
	}
	for _, f := range fFiles {
		for _, nb := range coMap[f] {
			add(nb, "cochange", f)
		}
	}
	return nextDirs, nextFiles, out
}

func (g *Graph) loadIndexedFiles(ctx context.Context) ([]string, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT path FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (g *Graph) loadReverseImports(ctx context.Context) (map[string][]string, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT src_file, dst_pkg FROM edges WHERE kind IN (?, ?)`, edgeImport, edgeTestImp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var src, dst string
		if err := rows.Scan(&src, &dst); err != nil {
			return nil, err
		}
		out[dst] = append(out[dst], src)
	}
	for k := range out {
		slices.Sort(out[k])
		out[k] = slices.Compact(out[k])
	}
	return out, rows.Err()
}

func (g *Graph) loadCochangeMap(ctx context.Context) (map[string][]string, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT file_a, file_b FROM cochange WHERE count >= ?`, cochangeMinCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		out[a] = append(out[a], b)
		out[b] = append(out[b], a)
	}
	for k := range out {
		slices.Sort(out[k])
	}
	return out, rows.Err()
}

// IndirectOverlaps reports pairs of tasks whose blast radius hits another task's owned paths.
func (g *Graph) IndirectOverlaps(ctx context.Context, tasks []TaskOwns, depth int) ([]IndirectOverlap, error) {
	if len(tasks) < 2 {
		return nil, nil
	}
	revImp, coMap, indexed, err := g.loadBlastInputs(ctx)
	if err != nil {
		return nil, err
	}
	specs := make([]ownSpec, len(tasks))
	for i, t := range tasks {
		specs[i] = parseOwnSpec(t.Owns, indexed)
	}
	var out []IndirectOverlap
	for i, a := range tasks {
		impacts := blastFrom(specs[i], depth, revImp, coMap)
		for j, b := range tasks {
			if i == j {
				continue
			}
			if ov, ok := matchIndirectOverlap(a.ID, b.ID, impacts, specs[j]); ok {
				out = append(out, ov)
			}
		}
	}
	return out, nil
}

func matchIndirectOverlap(fromID, toID string, impacts []Impact, toSpec ownSpec) (IndirectOverlap, bool) {
	var hits []string
	reason := ""
	for _, imp := range impacts {
		if toSpec.matches(imp.Path, imp.Dir) {
			hits = append(hits, imp.Path)
			if reason == "" {
				reason = imp.Reason
			}
		}
	}
	if len(hits) == 0 {
		return IndirectOverlap{}, false
	}
	return IndirectOverlap{FromTask: fromID, ToTask: toID, Reason: reason, Files: dedupStrings(hits)}, true
}
