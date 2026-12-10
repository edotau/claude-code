package serve

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
)

// Tool names, in the order of the design's tool table; capabilities.go lists the same set.
const (
	ToolSymbol       = "graph_symbol"
	ToolCallers      = "graph_callers"
	ToolCallees      = "graph_callees"
	ToolImplementers = "graph_implementers"
	ToolDependents   = "graph_dependents"
	ToolImpact       = "graph_impact"
	ToolCycles       = "graph_cycles"
	ToolCheck        = "graph_check"
	ToolView         = "graph_view"
	ToolSplit        = "graph_split"
	ToolChunks       = "graph_chunks"
	ToolSlice        = "graph_slice"
)

// ToolNames returns the 12 tool names in registration order.
func ToolNames() []string {
	return []string{
		ToolSymbol, ToolCallers, ToolCallees, ToolImplementers, ToolDependents, ToolImpact,
		ToolCycles, ToolCheck, ToolView, ToolSplit, ToolChunks, ToolSlice,
	}
}

type symbolArgs struct {
	Names []string `json:"names" jsonschema:"symbol names or node ids (sym:...) to look up"`
	Kind  string   `json:"kind,omitempty" jsonschema:"kind filter: func, method, type, interface, const, var, heading"`
	Limit int      `json:"limit,omitempty" jsonschema:"maximum rows returned; default 200, -1 means no limit"`
}

type callersArgs struct {
	Symbols []string `json:"symbols" jsonschema:"symbol names or node ids whose callers are wanted"`
	Depth   int      `json:"depth,omitempty" jsonschema:"hops to follow; default 1, -1 means unbounded"`
	MinTier string   `json:"min_tier,omitempty" jsonschema:"weakest tier kept: exact, extracted, inferred, ambiguous"`
	Tests   bool     `json:"tests,omitempty" jsonschema:"include test files and test edges"`
	Limit   int      `json:"limit,omitempty" jsonschema:"maximum rows returned; default 200, -1 means no limit"`
}

type calleesArgs struct {
	Symbols     []string `json:"symbols" jsonschema:"symbol names or node ids whose callees are wanted"`
	Depth       int      `json:"depth,omitempty" jsonschema:"hops to follow; default 1, -1 means unbounded"`
	MinTier     string   `json:"min_tier,omitempty" jsonschema:"weakest tier kept: exact, extracted, inferred, ambiguous"`
	Tests       bool     `json:"tests,omitempty" jsonschema:"include test files and test edges"`
	SideEffects bool     `json:"side_effects,omitempty" jsonschema:"only callees with external side effects"`
	Limit       int      `json:"limit,omitempty" jsonschema:"maximum rows returned; default 200, -1 means no limit"`
}

type implementersArgs struct {
	Targets []string `json:"targets" jsonschema:"interfaces (gives implementing types) or types (gives interfaces)"`
}

type dependentsArgs struct {
	Targets []string `json:"targets" jsonschema:"repo-relative paths, globs or import paths of packages"`
	Depth   int      `json:"depth,omitempty" jsonschema:"hops to follow; default 1, -1 means unbounded"`
	Limit   int      `json:"limit,omitempty" jsonschema:"maximum rows returned; default 200, -1 means no limit"`
}

type impactArgs struct {
	Targets []string `json:"targets,omitempty" jsonschema:"paths, globs or symbols whose blast radius is wanted"`
	Diff    string   `json:"diff,omitempty" jsonschema:"git revision range whose changed files and symbols become targets"`
	Depth   int      `json:"depth,omitempty" jsonschema:"hops to follow; default 2, -1 means unbounded"`
	History *bool    `json:"history,omitempty" jsonschema:"include co-change history edges; default true"`
}

type cyclesArgs struct {
	Level string `json:"level,omitempty" jsonschema:"grouping: package (default), dir, layer or symbol"`
}

type checkArgs struct {
	Targets []string `json:"targets,omitempty" jsonschema:"limit the layer check to these packages; default all"`
}

type viewArgs struct {
	Level   string   `json:"level" jsonschema:"grouping: layer, dir, package or level"`
	Targets []string `json:"targets,omitempty" jsonschema:"limit the view to these paths or packages"`
}

type splitArgs struct {
	Paths    []string `json:"paths" jsonschema:"repo-relative paths or globs to split into parts"`
	By       string   `json:"by,omitempty" jsonschema:"how waves are cut: layer, level or dir"`
	MaxParts int      `json:"max_parts,omitempty" jsonschema:"maximum parts per wave; default 5, -1 means no cap"`
}

type chunksArgs struct {
	Paths       []string `json:"paths" jsonschema:"repo-relative paths or globs to chunk in reading order"`
	TargetLines int      `json:"target_lines,omitempty" jsonschema:"target lines per chunk; default 1500"`
}

type sliceArgs struct {
	Targets      []string `json:"targets,omitempty" jsonschema:"file:line, file:start-end, file#Lline, file#Symbol, file, symbol names, or path scopes with grep"`
	Grep         string   `json:"grep,omitempty" jsonschema:"search pattern whose matching enclosing declarations are sliced in one call"`
	FixedStrings bool     `json:"fixed_strings,omitempty" jsonschema:"treat grep pattern as a literal string"`
	Callers      int      `json:"callers,omitempty" jsonschema:"maximum direct callers per symbol; default 5"`
	NoCallers    bool     `json:"no_callers,omitempty" jsonschema:"omit direct caller spans"`
	MaxLines     int      `json:"max_lines,omitempty" jsonschema:"maximum lines per sliced body; default 160, -1 means no cap"`
	ContextLines int      `json:"context_lines,omitempty" jsonschema:"fallback context radius for non-declaration lines; default 15"`
	Tests        bool     `json:"tests,omitempty" jsonschema:"include test symbols and test callers"`
	Limit        int      `json:"limit,omitempty" jsonschema:"maximum slices returned; default 200 (12 for grep), -1 means no limit"`
}

// addTool registers one typed tool whose handler maps its arguments to a Query and runs it through b.
func addTool[In any](s *mcp.Server, b binder, name, title, desc string, build func(In) graph.Query) {
	tool := &mcp.Tool{Name: name, Description: desc, Annotations: readOnly(title)}
	handler := func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, graph.Result, error) {
		return b.run(ctx, build(in))
	}
	mcp.AddTool(s, tool, handler)
}

// registerTools adds the 11 read-only graph tools; root and sync mode are set by binder.run, never by arguments.
func registerTools(s *mcp.Server, b binder) {
	registerSymbolTools(s, b)
	registerPackageTools(s, b)
	registerPlanTools(s, b)
}

func registerSymbolTools(s *mcp.Server, b binder) {
	addTool(s, b, ToolSymbol, "Find symbols", "Look up symbol nodes by name or id; returns nodes with file and lines.",
		func(a symbolArgs) graph.Query {
			return graph.Query{Op: graph.OpSymbol, Targets: a.Names, SymKind: graph.SymbolKind(a.Kind), Limit: a.Limit}
		})
	addTool(s, b, ToolCallers, "Find callers", "Who calls the given symbols; returns hits with depth, tier and site.",
		func(a callersArgs) graph.Query {
			return graph.Query{Op: graph.OpCallers, Targets: a.Symbols, Depth: a.Depth,
				MinTier: graph.Tier(a.MinTier), Tests: a.Tests, Limit: a.Limit}
		})
	addTool(s, b, ToolCallees, "Find callees", "What the given symbols call, external calls included; returns hits.",
		func(a calleesArgs) graph.Query {
			return graph.Query{Op: graph.OpCallees, Targets: a.Symbols, Depth: a.Depth,
				MinTier: graph.Tier(a.MinTier), Tests: a.Tests, SideEffects: a.SideEffects, Limit: a.Limit}
		})
	addTool(s, b, ToolImplementers, "Find implementers",
		"Types that satisfy the given interfaces, or interfaces a given type satisfies; returns hits.",
		func(a implementersArgs) graph.Query {
			return graph.Query{Op: graph.OpImplementers, Targets: a.Targets}
		})
	addTool(s, b, ToolSlice, "Slice declarations",
		"Extract complete enclosing function/method/class bodies (Go, Python, TS, Markdown) plus direct caller spans.",
		func(a sliceArgs) graph.Query {
			return graph.Query{
				Op: graph.OpSlice, Targets: a.Targets, Grep: a.Grep, FixedStrings: a.FixedStrings,
				Callers: a.Callers, NoCallers: a.NoCallers,
				MaxLines: a.MaxLines, ContextLines: a.ContextLines, Tests: a.Tests, Limit: a.Limit,
			}
		})
}

func registerPackageTools(s *mcp.Server, b binder) {
	addTool(s, b, ToolDependents, "Find dependents",
		"Packages that import the targets, directly or through others; returns hits and package edges.",
		func(a dependentsArgs) graph.Query {
			return graph.Query{Op: graph.OpDependents, Targets: a.Targets, Depth: a.Depth, Limit: a.Limit}
		})
	addTool(s, b, ToolImpact, "Blast radius",
		"Blast radius of paths, symbols or a git diff range; returns hits grouped by depth.",
		func(a impactArgs) graph.Query {
			return graph.Query{Op: graph.OpImpact, Targets: a.Targets, Diff: a.Diff, Depth: a.Depth,
				NoHistory: a.History != nil && !*a.History}
		})
	addTool(s, b, ToolCycles, "Find cycles", "Import or call cycles at the given level; returns each cycle as nodes.",
		func(a cyclesArgs) graph.Query {
			return graph.Query{Op: graph.OpCycles, Level: a.Level}
		})
	addTool(s, b, ToolCheck, "Layer check", "Check imports against layers.toml; returns the check report.",
		func(a checkArgs) graph.Query {
			return graph.Query{Op: graph.OpCheck, Targets: a.Targets}
		})
}

func registerPlanTools(s *mcp.Server, b binder) {
	addTool(s, b, ToolView, "Grouped view", "Roll the package graph up by layer, dir, package or level.",
		func(a viewArgs) graph.Query {
			return graph.Query{Op: graph.OpView, Level: a.Level, Targets: a.Targets}
		})
	addTool(s, b, ToolSplit, "Split into parts",
		"Split paths into waves of parts that never divide a package; returns the split.",
		func(a splitArgs) graph.Query {
			return graph.Query{Op: graph.OpSplit, Targets: a.Paths, By: graph.SplitBy(a.By), MaxParts: a.MaxParts}
		})
	addTool(s, b, ToolChunks, "Reading chunks", "Cut paths into reading chunks in dependency order; returns chunks.",
		func(a chunksArgs) graph.Query {
			return graph.Query{Op: graph.OpChunks, Targets: a.Paths, TargetLines: a.TargetLines}
		})
}
