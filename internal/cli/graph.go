package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// NewGraphVerb returns the top-level "graph" verb bound to gb.
func NewGraphVerb(gb GraphBackend) verb.Verb {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	return verb.FromSpec("query and check the repository code graph", func() verb.Spec { return graphSpec(gb) })
}

type graphGlobalFlags struct {
	rootFlag string
	format   string
	syncRaw  string
	tests    bool
	limit    int
	root     string
	syncMode graph.SyncMode
}

var graphGlobalValueFlags = []string{"root", "format", "sync", "limit"}

type graphSubHandler func(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int

func graphSpec(gb GraphBackend) verb.Spec {
	on := func(fn graphSubHandler) verb.Handler {
		return func(ctx context.Context, args []string, streams verb.IO) int { return fn(ctx, gb, args, streams) }
	}
	return verb.Spec{
		Name:       "graph",
		ValueFlags: graphGlobalValueFlags,
		Commands: []verb.Command{
			{Name: "check", Group: "ANALYSIS", Summary: "check layer rules and static quality", Run: on(runGraphCheck)},
			{Name: "chunks", Group: "ANALYSIS", Summary: "slice packages into declaration-aligned reading chunks", Run: on(runGraphChunks)},
			{Name: "cycles", Group: "ANALYSIS", Summary: "find dependency cycles", Run: on(runGraphCycles)},
			{Name: "impact", Group: "ANALYSIS", Summary: "compute blast radius for targets or --diff", Run: on(runGraphImpact)},
			{Name: "overlaps", Group: "ANALYSIS", Summary: "find indirect overlaps between task ownership sets", Run: on(runGraphOverlaps)},
			{Name: "split", Group: "ANALYSIS", Summary: "partition scope into dependency-ordered waves", Run: on(runGraphSplit)},
			{Name: "query", Group: "INDEX", Summary: "run a JSON Query from stdin and print Result JSON", Run: on(runGraphQuery)},
			{Name: "readme", Group: "INDEX", Summary: "render, write or check the generated package and layer map", Run: on(runGraphReadme)},
			{Name: "serve", Group: "INDEX", Summary: "run the MCP server (--mcp)", Run: on(runGraphServe)},
			{Name: "stats", Group: "INDEX", Summary: "show snapshot counts and language breakdown", Run: on(runGraphStats)},
			{Name: "sync", Group: "INDEX", Summary: "synchronize the codegraph index", Run: on(runGraphSync)},
			{Name: "callees", Group: "QUERY", Summary: "list callees of target symbols", Run: on(runGraphCallees)},
			{Name: "callers", Group: "QUERY", Summary: "list callers of target symbols", Run: on(runGraphCallers)},
			{Name: "dependencies", Group: "QUERY", Summary: "list packages imported by targets", Run: on(runGraphDependencies)},
			{Name: "dependents", Group: "QUERY", Summary: "list packages or files importing targets", Run: on(runGraphDependents)},
			{Name: "implementers", Group: "QUERY", Summary: "list types implementing an interface or vice versa", Run: on(runGraphImplementers)},
			{Name: "pkgs", Group: "QUERY", Summary: "list package-to-package import edges", Run: on(runGraphPkgs)},
			{Name: "slice", Group: "QUERY", Summary: "extract enclosing declaration bodies and caller spans", Run: on(runGraphSlice)},
			{Name: "symbol", Group: "QUERY", Summary: "resolve symbols by name or id", Run: on(runGraphSymbol)},
			{Name: "view", Group: "QUERY", Summary: "render grouped graph view", Run: on(runGraphView)},
		},
		Flags: verb.FlagRows(newGraphFlagSet("", new(graphGlobalFlags))),
	}
}

func newGraphFlagSet(sub string, g *graphGlobalFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("graph "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&g.rootFlag, "root", "", "checkout root directory")
	fs.StringVar(&g.format, "format", "text", "output format")
	fs.StringVar(&g.syncRaw, "sync", string(graph.SyncAuto), "sync mode (auto|skip|full)")
	fs.BoolVar(&g.tests, "tests", false, "include test files, symbols, and edges")
	fs.IntVar(&g.limit, "limit", 200, "maximum rows returned (0 = no limit)")
	return fs
}

func finalizeGlobalFlags(g *graphGlobalFlags, allowedFormats []string, errOut io.Writer) bool {
	if !slices.Contains(allowedFormats, g.format) {
		fmt.Fprintf(errOut, "claude-code graph: unsupported --format %q (want %s)\n",
			g.format, strings.Join(allowedFormats, "|"))
		return false
	}
	switch graph.SyncMode(g.syncRaw) {
	case graph.SyncAuto, graph.SyncSkip, graph.SyncFull:
		g.syncMode = graph.SyncMode(g.syncRaw)
	default:
		fmt.Fprintf(errOut, "claude-code graph: invalid --sync %q (want auto|skip|full)\n", g.syncRaw)
		return false
	}
	if g.limit < 0 {
		fmt.Fprintf(errOut, "claude-code graph: --limit must be >= 0\n")
		return false
	}
	g.root = paths.RepoRootOrDir(g.rootFlag)
	return true
}

// zeroUnbounded keeps an explicit 0 flag (no cap) apart from an unset Query field, which takes the default.
func zeroUnbounded(n int) int {
	if n == 0 {
		return graph.Unbounded
	}
	return n
}

func baseQuery(g graphGlobalFlags, op graph.Op) graph.Query {
	return graph.Query{
		Op:          op,
		Root:        g.root,
		Tests:       g.tests,
		Limit:       zeroUnbounded(g.limit),
		Sync:        g.syncMode,
		MinTier:     graph.TierInferred,
		MaxParts:    5,
		MaxPackages: 15,
		TargetLines: 1500,
	}
}

func runGraphSync(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("sync", &g)
	var full, syntaxOnly, noHistory bool
	fs.BoolVar(&full, "full", false, "rebuild the entire graph")
	fs.BoolVar(&syntaxOnly, "syntax-only", false, "skip Go type checker resolution")
	fs.BoolVar(&noHistory, "no-history", false, "skip git co-change history scan")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph sync [--full] [--syntax-only] [--no-history] [--root <dir>] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code graph sync: unexpected arguments: %v\n", pos)
		return verb.ExitUsage
	}
	res, err := gb.Sync(ctx, SyncOpts{
		Root:       g.root,
		Full:       full || g.syncMode == graph.SyncFull,
		SyntaxOnly: syntaxOnly,
		NoHistory:  noHistory,
	})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph sync: %v\n", err)
		return verb.ExitRuntime
	}
	if g.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatSyncText(streams.Out, res)
	return verb.ExitOK
}

func runGraphStats(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("stats", &g)
	var langs bool
	fs.BoolVar(&langs, "langs", false, "show per-language file counts")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph stats [--langs] [--root <dir>] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code graph stats: unexpected arguments: %v\n", pos)
		return verb.ExitUsage
	}
	res, err := gb.Query(ctx, baseQuery(g, graph.OpStats))
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph stats: %v\n", err)
		return verb.ExitRuntime
	}
	if g.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatStatsText(streams.Out, res, langs)
	return verb.ExitOK
}

func runGraphSymbol(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("symbol", &g)
	var kindRaw string
	fs.StringVar(&kindRaw, "kind", "", "filter by symbol kind (func|method|type|interface|const|var|heading)")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph symbol <name or id>... [--kind <kind>] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code graph symbol: at least one <name or id> is required")
		return verb.ExitUsage
	}
	if kindRaw != "" && !validSymbolKind(kindRaw) {
		fmt.Fprintf(streams.Err, "claude-code graph symbol: invalid --kind %q\n", kindRaw)
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpSymbol)
	q.Targets = pos
	q.SymKind = graph.SymbolKind(kindRaw)
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphCallers(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("callers", &g)
	depth := 1
	minTier := string(graph.TierInferred)
	fs.IntVar(&depth, "depth", 1, "traversal depth (0 = unbounded)")
	fs.StringVar(&minTier, "min-tier", string(graph.TierInferred), "minimum confidence tier (exact|extracted|inferred|ambiguous)")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph callers <symbol>... [--depth <n>] [--min-tier <tier>] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code graph callers: at least one <symbol> is required")
		return verb.ExitUsage
	}
	tier, ok := parseTier(minTier, depth, streams.Err)
	if !ok {
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpCallers)
	q.Targets = pos
	q.Depth = zeroUnbounded(depth)
	q.MinTier = tier
	q.Kinds = []graph.EdgeKind{graph.EdgeCalls}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphCallees(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("callees", &g)
	depth := 1
	minTier := string(graph.TierInferred)
	var sideEffects bool
	fs.IntVar(&depth, "depth", 1, "traversal depth (0 = unbounded)")
	fs.StringVar(&minTier, "min-tier", string(graph.TierInferred), "minimum confidence tier (exact|extracted|inferred|ambiguous)")
	fs.BoolVar(&sideEffects, "side-effects", false, "filter callees to stdlib I/O side-effect packages")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph callees <symbol>... [--depth <n>] [--min-tier <tier>] [--side-effects] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code graph callees: at least one <symbol> is required")
		return verb.ExitUsage
	}
	tier, ok := parseTier(minTier, depth, streams.Err)
	if !ok {
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpCallees)
	q.Targets = pos
	q.Depth = zeroUnbounded(depth)
	q.MinTier = tier
	q.SideEffects = sideEffects
	q.Kinds = []graph.EdgeKind{graph.EdgeCalls}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphImplementers(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("implementers", &g)
	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph implementers <interface or type>... [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code graph implementers: at least one <interface or type> is required")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpImplementers)
	q.Targets = pos
	q.Depth = 1
	q.Kinds = []graph.EdgeKind{graph.EdgeImplements}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphDependents(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("dependents", &g)
	depth := 1
	fs.IntVar(&depth, "depth", 1, "traversal depth (0 = unbounded)")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph dependents <path or pkg>... [--depth <n>] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 || depth < 0 {
		fmt.Fprintln(streams.Err, "claude-code graph dependents: require <path or pkg>... and --depth >= 0")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpDependents)
	q.Targets = pos
	q.Depth = zeroUnbounded(depth)
	q.Kinds = []graph.EdgeKind{graph.EdgeImports, graph.EdgeReferences}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphDependencies(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("dependencies", &g)
	depth := 1
	var external bool
	fs.IntVar(&depth, "depth", 1, "traversal depth (0 = unbounded)")
	fs.BoolVar(&external, "external", false, "include external and stdlib packages")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph dependencies <path or pkg>... [--depth <n>] [--external] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) == 0 || depth < 0 {
		fmt.Fprintln(streams.Err, "claude-code graph dependencies: require <path or pkg>... and --depth >= 0")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpDependencies)
	q.Targets = pos
	q.Depth = zeroUnbounded(depth)
	q.External = external
	q.Kinds = []graph.EdgeKind{graph.EdgeImports}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphImpact(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("impact", &g)
	var diff string
	depth := 2
	var noHistory, withNotes bool
	fs.BoolVar(&withNotes, "with-notes", false, "include memory notes citing impacted nodes")
	fs.StringVar(&diff, "diff", "", "git revision range for changed targets")
	fs.IntVar(&depth, "depth", 2, "traversal depth (0 = unbounded)")
	fs.BoolVar(&noHistory, "no-history", false, "exclude co_change edges")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph impact [<target>...] [--diff <rev>] [--depth <n>] [--no-history] [--with-notes] [--format text|json]")
	if code != -1 {
		return code
	}
	if (len(pos) == 0 && diff == "") || depth < 0 {
		fmt.Fprintln(streams.Err, "claude-code graph impact: provide <target>... or --diff <rev> with --depth >= 0")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpImpact)
	q.Targets = pos
	q.Diff = diff
	q.Depth = zeroUnbounded(depth)
	q.NoHistory = noHistory
	if withNotes {
		return execImpactWithNotes(ctx, gb, q, g.format, streams)
	}
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func execImpactWithNotes(ctx context.Context, gb GraphBackend, q graph.Query, format string, streams verb.IO) int {
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph impact: %v\n", err)
		return verb.ExitRuntime
	}
	rows, err := gb.NotesFor(ctx, impactNodeIDs(res))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(streams.Err, "claude-code graph impact: memory index not found; build it with claude-code memory reindex")
	} else if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph impact: %v\n", err)
		return verb.ExitRuntime
	}
	notes := make([]string, 0, len(rows))
	for _, row := range rows {
		label := row.Path
		if label == "" {
			label = row.Name
		}
		notes = append(notes, strings.Join(strings.Fields(label+"  "+row.Description), " "))
	}
	if format == "json" {
		// Override omitempty only here so an opted-in lookup always yields a notes array.
		return verb.WriteJSONExit(streams, struct {
			graph.Result
			Notes []string `json:"notes"`
		}{res, append(append([]string{}, res.Notes...), notes...)})
	}
	formatResultText(streams.Out, res)
	fmt.Fprintln(streams.Out, "notes:")
	formatNotes(streams.Out, notes)
	return verb.ExitOK
}

func impactNodeIDs(res graph.Result) []graph.NodeID {
	nodes := make([]graph.NodeID, 0, len(res.Nodes)+2*len(res.Hits))
	for _, node := range res.Nodes {
		nodes = append(nodes, node.ID)
	}
	// From can name the original target even when it is not itself a hit.
	for _, hit := range res.Hits {
		nodes = append(nodes, hit.Node.ID, hit.From)
	}
	slices.Sort(nodes)
	return slices.DeleteFunc(slices.Compact(nodes), func(id graph.NodeID) bool { return id == "" })
}

func runGraphCycles(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("cycles", &g)
	level := "package"
	fs.StringVar(&level, "level", "package", "cycle granularity (package|dir|layer|symbol)")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph cycles [--level package|dir|layer|symbol] [--format text|json]")
	if code != -1 {
		return code
	}
	if !slices.Contains([]string{"package", "dir", "layer", "symbol"}, level) {
		fmt.Fprintf(streams.Err, "claude-code graph cycles: invalid --level %q (want package|dir|layer|symbol)\n", level)
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpCycles)
	q.Targets = pos
	q.Level = level
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphCheck(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("check", &g)
	var rulesFlag string
	var waived, exitCode bool
	fs.StringVar(&rulesFlag, "rules", "", "layer rules file path or '-' for stdin")
	fs.BoolVar(&waived, "waived", false, "include waived violations in report")
	fs.BoolVar(&exitCode, "exit-code", false, "exit 1 when check report is not clean")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph check [--rules <file|->] [--waived] [--exit-code] [--format text|json]")
	if code != -1 {
		return code
	}
	rulesPath, cleanup, err := resolveRulesArg(rulesFlag, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph check: %v\n", err)
		return verb.ExitRuntime
	}
	defer cleanup()

	q := baseQuery(g, graph.OpCheck)
	q.Targets = pos
	q.Rules = rulesPath
	q.Waived = waived
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph check: %v\n", err)
		return verb.ExitRuntime
	}
	if g.format == "json" {
		if code := verb.WriteJSONExit(streams, res); code != verb.ExitOK {
			return code
		}
	} else {
		renderCheckOutput(streams.Out, gb, res, waived)
	}
	if exitCode && (res.Check == nil || !res.Check.Clean) {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func runGraphPkgs(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("pkgs", &g)
	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json", "edges"}, streams,
		"usage: claude-code graph pkgs [<path>...] [--format text|json|edges]")
	if code != -1 {
		return code
	}
	q := baseQuery(g, graph.OpDependencies)
	q.Targets = pos
	q.Depth = 1
	q.Kinds = []graph.EdgeKind{graph.EdgeImports}
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph pkgs: %v\n", err)
		return verb.ExitRuntime
	}
	switch g.format {
	case "json":
		return verb.WriteJSONExit(streams, res)
	case "edges":
		formatPkgEdgesRaw(streams.Out, res)
		return verb.ExitOK
	default:
		formatPkgEdgesText(streams.Out, res)
		return verb.ExitOK
	}
}

func runGraphView(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("view", &g)
	level := string(graph.ViewLayer)
	var rulesFlag string
	fs.StringVar(&level, "level", string(graph.ViewLayer), "view grouping (layer|dir|package|level)")
	fs.StringVar(&rulesFlag, "rules", "", "layer rules file path or '-' for stdin")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json", "mermaid", "dot"}, streams,
		"usage: claude-code graph view [--level layer|dir|package|level] [--rules <file|->] [--format text|json|mermaid|dot]")
	if code != -1 {
		return code
	}
	if !slices.Contains([]string{"layer", "dir", "package", "level"}, level) {
		fmt.Fprintf(streams.Err, "claude-code graph view: invalid --level %q (want layer|dir|package|level)\n", level)
		return verb.ExitUsage
	}
	rulesPath, cleanup, err := resolveRulesArg(rulesFlag, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph view: %v\n", err)
		return verb.ExitRuntime
	}
	defer cleanup()

	q := baseQuery(g, graph.OpView)
	q.Targets = pos
	q.Level = level
	q.Rules = rulesPath
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph view: %v\n", err)
		return verb.ExitRuntime
	}
	if g.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	return renderViewOutput(streams, gb, res, g.format)
}

func runGraphSplit(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("split", &g)
	var by, rulesFlag string
	maxParts, maxPackages, maxWaves := 5, 15, 0
	fs.StringVar(&by, "by", "", "wave cutting strategy (layer|level|dir)")
	fs.IntVar(&maxParts, "max-parts", 5, "maximum parts per wave (0 = no cap)")
	fs.IntVar(&maxPackages, "max-packages", 15, "maximum packages per part (0 = no cap)")
	fs.IntVar(&maxWaves, "max-waves", 0, "maximum waves (0 = unmerged)")
	fs.StringVar(&rulesFlag, "rules", "", "layer rules file path or '-' for stdin")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json", "mermaid"}, streams,
		"usage: claude-code graph split [<path>...] [--by layer|level|dir] [--max-parts <n>] [--max-packages <n>] [--max-waves <n>] [--rules <file|->] [--format text|json|mermaid]")
	if code != -1 {
		return code
	}
	if by != "" && !slices.Contains([]string{"layer", "level", "dir"}, by) {
		fmt.Fprintf(streams.Err, "claude-code graph split: invalid --by %q (want layer|level|dir)\n", by)
		return verb.ExitUsage
	}
	rulesPath, cleanup, err := resolveRulesArg(rulesFlag, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph split: %v\n", err)
		return verb.ExitRuntime
	}
	defer cleanup()

	q := baseQuery(g, graph.OpSplit)
	q.Targets = pos
	q.By = graph.SplitBy(by)
	q.MaxParts = zeroUnbounded(maxParts)
	q.MaxPackages = zeroUnbounded(maxPackages)
	q.MaxWaves = maxWaves
	q.Rules = rulesPath
	return execSplitAndRender(ctx, gb, q, g.format, streams)
}

func execSplitAndRender(ctx context.Context, gb GraphBackend, q graph.Query, format string, streams verb.IO) int {
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph split: %v\n", err)
		return verb.ExitRuntime
	}
	switch format {
	case "json":
		return verb.WriteJSONExit(streams, res)
	case "mermaid":
		if res.Split != nil {
			out := gb.RenderSplitMermaid(*res.Split)
			if out == "" {
				out = formatSplitMermaid(*res.Split)
			}
			verb.WriteLine(streams.Out, out)
		}
		return verb.ExitOK
	default:
		formatSplitText(streams.Out, res)
		return verb.ExitOK
	}
}

func runGraphOverlaps(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("overlaps", &g)
	var tasksFlag string
	depth := 1
	fs.StringVar(&tasksFlag, "tasks", "", "JSON file of []TaskOwns or '-' for stdin")
	fs.IntVar(&depth, "depth", 1, "traversal depth (0 = unbounded)")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph overlaps --tasks <file|-> [--depth <n>] [--format text|json]")
	if code != -1 {
		return code
	}
	if tasksFlag == "" || len(pos) > 0 || depth < 0 {
		fmt.Fprintln(streams.Err, "claude-code graph overlaps: require --tasks <file|-> and --depth >= 0")
		return verb.ExitUsage
	}
	tasks, err := loadTasksArg(tasksFlag, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph overlaps: %v\n", err)
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpOverlaps)
	q.Tasks = tasks
	q.Depth = zeroUnbounded(depth)
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphChunks(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("chunks", &g)
	targetLines := 1500
	fs.IntVar(&targetLines, "target-lines", 1500, "target lines per chunk")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph chunks [<path>...] [--target-lines <n>] [--format text|json]")
	if code != -1 {
		return code
	}
	if targetLines <= 0 {
		fmt.Fprintln(streams.Err, "claude-code graph chunks: --target-lines must be > 0")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpChunks)
	q.Targets = pos
	q.TargetLines = targetLines
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

func runGraphSlice(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("slice", &g)
	callers, maxLines, ctxLines := 5, 160, 15
	var noCallers, fixedStrings bool
	var grep string
	fs.StringVar(&grep, "grep", "", "slice enclosing declarations matching pattern")
	fs.BoolVar(&fixedStrings, "fixed-strings", false, "treat --grep pattern as a literal string")
	fs.BoolVar(&fixedStrings, "F", false, "shorthand for --fixed-strings")
	fs.IntVar(&callers, "callers", 5, "maximum direct callers per symbol (0 disables)")
	fs.BoolVar(&noCallers, "no-callers", false, "omit direct caller spans")
	fs.IntVar(&maxLines, "max-lines", 160, "maximum lines per sliced body (0 = unbounded)")
	fs.IntVar(&ctxLines, "context", 15, "fallback context radius around non-declaration lines")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph slice [<target>...] [--grep <pat> [-F]] [--callers <n>] [--no-callers] [--max-lines <n>] [--context <n>] [--format text|json]")
	if code != -1 {
		return code
	}
	grep = strings.TrimSpace(grep)
	if (len(pos) == 0 && grep == "") || callers < 0 || maxLines < 0 || ctxLines < 0 {
		fmt.Fprintln(streams.Err, "claude-code graph slice: require at least one target or --grep with non-negative limits")
		return verb.ExitUsage
	}
	q := baseQuery(g, graph.OpSlice)
	q.Targets = pos
	q.Grep = grep
	q.FixedStrings = fixedStrings
	q.Callers = callers
	q.NoCallers = noCallers || callers == 0
	q.MaxLines = zeroUnbounded(maxLines)
	q.ContextLines = ctxLines
	return execQueryAndRender(ctx, gb, q, g.format, streams)
}

// structureDoc holds the generated package tree and layer graph; the README only links to it.
const structureDoc = "docs/reference/layers.md"

func runGraphReadme(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("readme", &g)
	var writeFlag, checkFlag, exitCode bool
	fileFlag := structureDoc
	var rulesFlag string
	fs.BoolVar(&writeFlag, "write", false, "update the structure section in --file")
	fs.BoolVar(&checkFlag, "check", false, "verify the structure section in --file matches the tree")
	fs.StringVar(&fileFlag, "file", structureDoc, "file that holds the generated structure section")
	fs.StringVar(&rulesFlag, "rules", "", "layer rules file path or '-' for stdin")
	fs.BoolVar(&exitCode, "exit-code", false, "exit 1 when --check finds drift")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph readme [--write|--check [--exit-code]] [--file F] [--rules <file|->] [--format text|json]")
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (writeFlag && checkFlag) {
		fmt.Fprintln(streams.Err, "claude-code graph readme: unexpected arguments or mutually exclusive --write and --check")
		return verb.ExitUsage
	}
	rulesPath, cleanup, err := resolveRulesArg(rulesFlag, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph readme: %v\n", err)
		return verb.ExitRuntime
	}
	defer cleanup()

	res, err := gb.Readme(ctx, ReadmeOpts{
		Root:  g.root,
		File:  fileFlag,
		Rules: rulesPath,
		Write: writeFlag,
		Check: checkFlag,
	})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph readme: %v\n", err)
		return verb.ExitRuntime
	}
	// R40: drift is a report and exits 0; only --check --exit-code turns it into a failing exit.
	driftCode := verb.ExitOK
	if checkFlag && exitCode && !res.Equal {
		driftCode = verb.ExitRuntime
	}
	return finishGraphReadme(streams, res, g.format, fileFlag, writeFlag, checkFlag, driftCode)
}

func finishGraphReadme(streams verb.IO, res ReadmeResult, format, fileFlag string, writeFlag, checkFlag bool, driftCode int) int {
	if format == "json" {
		if code := verb.WriteJSONExit(streams, res); code != verb.ExitOK {
			return code
		}
		return driftCode
	}
	if checkFlag {
		formatReadmeCheckText(streams.Out, res)
		return driftCode
	}
	if writeFlag {
		if res.Changed {
			fmt.Fprintf(streams.Out, "updated %s\n", fileFlag)
		} else {
			fmt.Fprintf(streams.Out, "%s unchanged\n", fileFlag)
		}
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, res.Rendered)
	return verb.ExitOK
}

func runGraphQuery(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("query", &g)
	// query always answers JSON, so that is its default and its only accepted format.
	_ = fs.Set("format", "json")
	pos, code := parseGraphSubFlags(fs, &g, args, []string{"json"}, streams,
		"usage: claude-code graph query [--root <dir>] [--format json] < query.json")
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code graph query: unexpected arguments: %v\n", pos)
		return verb.ExitUsage
	}
	var q graph.Query
	dec := json.NewDecoder(streams.In)
	if err := dec.Decode(&q); err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph query: decode query JSON: %v\n", err)
		return verb.ExitUsage
	}
	if q.Rules == "-" {
		// Standard input already carried the query, so there is nothing left to read a rule file from.
		fmt.Fprintln(streams.Err, `claude-code graph query: "rules": "-" is not supported; pass a rule file path`)
		return verb.ExitUsage
	}
	if q.Root == "" {
		q.Root = g.root
	}
	q = q.Normalized()
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph query: %v\n", err)
		return verb.ExitRuntime
	}
	return verb.WriteJSONExit(streams, res)
}

func runGraphServe(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var g graphGlobalFlags
	fs := newGraphFlagSet("serve", &g)
	var mcpFlag bool
	fs.BoolVar(&mcpFlag, "mcp", false, "serve MCP over stdio")

	pos, code := parseGraphSubFlags(fs, &g, args, []string{"text", "json"}, streams,
		"usage: claude-code graph serve --mcp [--root <dir>]")
	if code != -1 {
		return code
	}
	if !mcpFlag || len(pos) > 0 {
		fmt.Fprintln(streams.Err, "claude-code graph serve: --mcp is required and takes no positional arguments")
		return verb.ExitUsage
	}
	if err := gb.ServeMCP(ctx, g.root, streams.In, streams.Out); err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph serve: %v\n", err)
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func execQueryAndRender(ctx context.Context, gb GraphBackend, q graph.Query, format string, streams verb.IO) int {
	res, err := gb.Query(ctx, q)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph %s: %v\n", q.Op, err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatResultText(streams.Out, res)
	return verb.ExitOK
}

func parseGraphSubFlags(
	fs *flag.FlagSet,
	g *graphGlobalFlags,
	args []string,
	allowedFormats []string,
	streams verb.IO,
	usageLine string,
) ([]string, int) {
	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, usageLine)
	})
	if code != -1 {
		return nil, code
	}
	if !finalizeGlobalFlags(g, allowedFormats, streams.Err) {
		return nil, verb.ExitUsage
	}
	return pos, -1
}

func validSymbolKind(raw string) bool {
	switch graph.SymbolKind(raw) {
	case graph.SymFunc, graph.SymMethod, graph.SymType, graph.SymInterface,
		graph.SymConst, graph.SymVar, graph.SymHeading:
		return true
	}
	return false
}

func parseTier(raw string, depth int, errOut io.Writer) (graph.Tier, bool) {
	if depth < 0 {
		fmt.Fprintln(errOut, "claude-code graph: --depth must be >= 0")
		return "", false
	}
	tier := graph.Tier(raw)
	if tier.Rank() == 0 {
		fmt.Fprintf(errOut, "claude-code graph: invalid --min-tier %q (want exact|extracted|inferred|ambiguous)\n", raw)
		return "", false
	}
	return tier, true
}

func resolveRulesArg(rulesFlag string, in io.Reader) (string, func(), error) {
	noop := func() {}
	if rulesFlag != "-" {
		return rulesFlag, noop, nil
	}
	data, err := io.ReadAll(in)
	if err != nil {
		return "", noop, fmt.Errorf("read rules from stdin: %w", err)
	}
	tmp, err := os.CreateTemp("", "claude-code-layers-*.toml")
	if err != nil {
		return "", noop, fmt.Errorf("create temp rules file: %w", err)
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", noop, fmt.Errorf("write temp rules file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", noop, fmt.Errorf("close temp rules file: %w", err)
	}
	return name, cleanup, nil
}

func loadTasksArg(tasksFlag string, in io.Reader) ([]graph.TaskOwns, error) {
	var data []byte
	var err error
	if tasksFlag == "-" {
		data, err = io.ReadAll(in)
	} else {
		data, err = os.ReadFile(tasksFlag)
	}
	if err != nil {
		return nil, fmt.Errorf("read tasks %q: %w", tasksFlag, err)
	}
	var tasks []graph.TaskOwns
	if err := json.Unmarshal(data, &tasks); err != nil {
		return nil, fmt.Errorf("decode tasks JSON: %w", err)
	}
	return tasks, nil
}
