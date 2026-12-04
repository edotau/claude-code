package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// tarjan finds strongly connected components without recursion; symbol graphs can be deeper than a goroutine stack.
type tarjan struct {
	adj   map[string][]string
	index map[string]int
	low   map[string]int
	on    map[string]bool
	stack []string
	out   [][]string
}

type tarjanFrame struct {
	node string
	edge int
}

// stronglyConnected returns components dependencies-first: a component follows every component it has an edge to.
func stronglyConnected(adj map[string][]string) [][]string {
	t := &tarjan{adj: adj, index: make(map[string]int), low: make(map[string]int), on: make(map[string]bool)}
	for _, node := range slices.Sorted(maps.Keys(adj)) {
		if _, seen := t.index[node]; !seen {
			t.visit(node)
		}
	}
	return t.out
}

func (t *tarjan) enter(node string) {
	t.index[node], t.low[node] = len(t.index), len(t.index)
	t.stack = append(t.stack, node)
	t.on[node] = true
}

func (t *tarjan) visit(root string) {
	t.enter(root)
	work := []tarjanFrame{{node: root}}
	for len(work) > 0 {
		top := &work[len(work)-1]
		if top.edge < len(t.adj[top.node]) {
			child := t.adj[top.node][top.edge]
			top.edge++
			if _, seen := t.index[child]; !seen {
				t.enter(child)
				work = append(work, tarjanFrame{node: child})
			} else if t.on[child] {
				t.low[top.node] = min(t.low[top.node], t.index[child])
			}
			continue
		}
		node := top.node
		work = work[:len(work)-1]
		if len(work) > 0 {
			parent := work[len(work)-1].node
			t.low[parent] = min(t.low[parent], t.low[node])
		}
		if t.low[node] == t.index[node] {
			t.pop(node)
		}
	}
}

func (t *tarjan) pop(root string) {
	var component []string
	for {
		node := t.stack[len(t.stack)-1]
		t.stack = t.stack[:len(t.stack)-1]
		t.on[node] = false
		component = append(component, node)
		if node == root {
			break
		}
	}
	slices.Sort(component)
	t.out = append(t.out, component)
}

// opCycles reports components of more than one node at package, dir, layer or symbol level.
func (idx *Index) opCycles(ctx context.Context, q graph.Query, res *graph.Result) error {
	adj, err := idx.cycleGraph(ctx, q)
	if err != nil {
		return err
	}
	var cycles [][]graph.NodeID
	for _, component := range stronglyConnected(adj) {
		if len(component) < 2 {
			continue
		}
		ids := make([]graph.NodeID, len(component))
		for i, name := range component {
			ids[i] = graph.NodeID(name)
		}
		cycles = append(cycles, ids)
	}
	slices.SortFunc(cycles, func(a, b []graph.NodeID) int { return slices.Compare(a, b) })
	res.Cycles, res.More = limitRows(cycles, q.Limit, res.More)
	return nil
}

func (idx *Index) cycleGraph(ctx context.Context, q graph.Query) (map[string][]string, error) {
	switch q.Level {
	case "symbol":
		return idx.symbolCallGraph(ctx, q)
	case "", string(graph.ViewPackage), string(graph.ViewDir), string(graph.ViewLayer):
	default:
		return nil, fmt.Errorf("unknown cycle level %q (want package, dir, layer or symbol)", q.Level)
	}
	imports, err := idx.importGraph(ctx, q.Tests)
	if err != nil {
		return nil, err
	}
	rules, hasRules := idx.fileRules()
	name := func(dir string) string {
		if q.Level == "" || q.Level == string(graph.ViewPackage) {
			return "pkg:" + dir
		}
		return groupOf(rules, hasRules, q.Level, dir)
	}
	sets := make(map[string]map[string]bool)
	for from, targets := range imports {
		for _, to := range targets {
			if a, b := name(from), name(to); a != b {
				if sets[a] == nil {
					sets[a] = make(map[string]bool)
				}
				sets[a][b] = true
			}
		}
	}
	adj := make(map[string][]string, len(sets))
	for from, targets := range sets {
		adj[from] = slices.Sorted(maps.Keys(targets))
	}
	return adj, nil
}

// symbolCallGraph is the calls graph at or above the minimum tier; direct self-recursion is not a cycle here.
func (idx *Index) symbolCallGraph(ctx context.Context, q graph.Query) (map[string][]string, error) {
	var tiers []string
	for _, tier := range []graph.Tier{graph.TierExact, graph.TierExtracted, graph.TierInferred, graph.TierAmbiguous} {
		if tier.AtLeast(q.MinTier) {
			tiers = append(tiers, "'"+string(tier)+"'")
		}
	}
	adj := make(map[string][]string)
	err := queryRows(ctx, idx.db, `SELECT DISTINCT s.key, d.key FROM edges e
		JOIN nodes s ON s.id = e.src JOIN nodes d ON d.id = e.dst
		WHERE e.kind = 'calls' AND d.kind = 'symbol' AND s.id <> d.id AND (? OR e.is_test = 0)
		  AND e.tier IN (`+strings.Join(tiers, ",")+`) ORDER BY s.key, d.key`,
		[]any{boolInt(q.Tests)}, func(rows *sql.Rows) error {
			var from, to string
			if err := rows.Scan(&from, &to); err != nil {
				return err
			}
			adj[from] = append(adj[from], to)
			return nil
		})
	return adj, err
}
