package graph

// Unbounded in Depth, Limit, MaxParts or MaxPackages asks for no cap; 0 there means unset and takes the default.
const Unbounded = -1

// Query is the one request type for the CLI, the MCP server and Go callers.
type Query struct {
	Op           Op         `json:"op"`
	Root         string     `json:"root,omitempty"`
	Targets      []string   `json:"targets,omitempty"`
	Diff         string     `json:"diff,omitempty"`
	Depth        int        `json:"depth,omitempty"`
	Kinds        []EdgeKind `json:"kinds,omitempty"`
	MinTier      Tier       `json:"min_tier,omitempty"`
	Tests        bool       `json:"tests,omitempty"`
	Level        string     `json:"level,omitempty"`
	Rules        string     `json:"rules,omitempty"`
	By           SplitBy    `json:"by,omitempty"`
	MaxParts     int        `json:"max_parts,omitempty"`
	MaxPackages  int        `json:"max_packages,omitempty"`
	MaxWaves     int        `json:"max_waves,omitempty"`
	Tasks        []TaskOwns `json:"tasks,omitempty"`
	TargetLines  int        `json:"target_lines,omitempty"`
	Limit        int        `json:"limit,omitempty"`
	Sync         SyncMode   `json:"sync,omitempty"`
	SideEffects  bool       `json:"side_effects,omitempty"`
	SymKind      SymbolKind `json:"sym_kind,omitempty"`
	External     bool       `json:"external,omitempty"`
	NoHistory    bool       `json:"no_history,omitempty"`
	Waived       bool       `json:"waived,omitempty"`
	ReadOnlySync bool       `json:"read_only_sync,omitempty"`
	MaxLines     int        `json:"max_lines,omitempty"`
	Callers      int        `json:"callers,omitempty"`
	NoCallers    bool       `json:"no_callers,omitempty"`
	ContextLines int        `json:"context_lines,omitempty"`
	Grep         string     `json:"grep,omitempty"`
	FixedStrings bool       `json:"fixed_strings,omitempty"`
}

// Normalized returns a copy with the documented defaults filled in.
func (q Query) Normalized() Query {
	if q.Depth == 0 && q.Op == OpImpact {
		q.Depth = 2
	} else if q.Depth == 0 && q.Op != OpOverlaps {
		q.Depth = 1
	}
	if q.MinTier == "" {
		q.MinTier = TierInferred
	}
	if q.MaxParts == 0 {
		q.MaxParts = 5
	}
	if q.MaxPackages == 0 {
		q.MaxPackages = 15
	}
	if q.TargetLines == 0 {
		q.TargetLines = 1500
	}
	if q.Limit == 0 {
		q.Limit = 200
	}
	if q.Sync == "" {
		q.Sync = SyncAuto
	}
	return q
}

// Hit is one node reached by a neighbour or impact query.
type Hit struct {
	Node  Node     `json:"node"`
	Depth int      `json:"depth"`
	Via   EdgeKind `json:"via"`
	Basis Basis    `json:"basis"`
	From  NodeID   `json:"from"`
	Tier  Tier     `json:"tier"`
	Site  string   `json:"site,omitempty"`
}

// Result is the one answer type for every Op.
type Result struct {
	Schema     int          `json:"schema"`
	Op         Op           `json:"op"`
	Snapshot   Snapshot     `json:"snapshot"`
	Nodes      []Node       `json:"nodes,omitempty"`
	Edges      []Edge       `json:"edges,omitempty"`
	Hits       []Hit        `json:"hits,omitempty"`
	PkgEdges   []PkgEdge    `json:"pkg_edges,omitempty"`
	Cycles     [][]NodeID   `json:"cycles,omitempty"`
	Check      *CheckReport `json:"check,omitempty"`
	View       *View        `json:"view,omitempty"`
	Split      *Split       `json:"split,omitempty"`
	Overlaps   []Overlap    `json:"overlaps,omitempty"`
	Chunks     []Chunk      `json:"chunks,omitempty"`
	Slices     []CodeSlice  `json:"slices,omitempty"`
	Surfaces   []Surface    `json:"surfaces,omitempty"` // impact: declared surfaces the targets reach
	Unresolved []string     `json:"unresolved,omitempty"`
	More       int          `json:"more,omitempty"`
	Notes      []string     `json:"notes,omitempty"`
}
