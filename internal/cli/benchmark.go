package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

func hasBenchmarkFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--benchmark" || a == "-benchmark" || strings.HasPrefix(a, "--benchmark=") || strings.HasPrefix(a, "-benchmark=") {
			return !strings.HasSuffix(strings.ToLower(a), "=false") && !strings.HasSuffix(a, "=0")
		}
	}
	return false
}

func stripBenchmarkFlag(args []string) []string {
	out := make([]string, 0, len(args))
	afterDash := false
	for _, a := range args {
		if a == "--" {
			afterDash = true
		}
		if !afterDash && (a == "--benchmark" || a == "-benchmark" || strings.HasPrefix(a, "--benchmark=") || strings.HasPrefix(a, "-benchmark=")) {
			continue
		}
		out = append(out, a)
	}
	return out
}

type benchBaseFlags struct {
	lang        string
	targets     string
	filter      string
	benchCmd    string
	benchtime   string
	count       int
	short       bool
	trackTokens bool
	profile     string
	timeout     string
}

func bindBenchBaseFlags(fs *flag.FlagSet, f *benchBaseFlags) {
	fs.StringVar(&f.lang, "lang", "auto", "language driver (auto|go|typescript|python|rust|command|cli; cli times whole commands)")
	fs.StringVar(&f.targets, "targets", "", "comma-separated packages, directories, or files")
	fs.StringVar(&f.filter, "filter", "", "benchmark name filter/regex")
	fs.StringVar(&f.benchCmd, "bench-cmd", "", "custom benchmark command for any language")
	fs.StringVar(&f.benchtime, "benchtime", "200ms", "per-benchmark duration (Go -benchtime)")
	fs.IntVar(&f.count, "count", 6, "samples per side (4+ enables significance testing)")
	fs.BoolVar(&f.short, "short", true, "pass -short to skip soak benchmarks")
	fs.BoolVar(&f.trackTokens, "track-tokens", false, "track and gate token usage metrics")
	fs.StringVar(&f.profile, "profile", "auto", "profile cards (off|auto|deep|ai)")
	fs.StringVar(&f.timeout, "timeout", "", "per-command Go duration timeout")
}

type benchRunFlags struct {
	benchBaseFlags
	verifyCmd          string
	mode               string
	rounds             int
	maxConvergeRounds  int
	deltaBPS           int
	maxRegressBPS      int
	maxTokenRegressBPS int
	earlyStop          bool
	optimize           bool
	evalSkills         string
	saveBaseline       bool
	buildBase          bool
	quiesceWait        string
	opts               workflow.RunOpts
}

func newBenchRunFlagSet(name string, f *benchRunFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("benchmark", true, "run benchmark optimization and regression loop")
	bindBenchBaseFlags(fs, &f.benchBaseFlags)
	fs.StringVar(&f.verifyCmd, "verify-cmd", "", "custom build+test verification command")
	fs.StringVar(&f.mode, "mode", "default", "loop policy (default|rounds|converge)")
	fs.IntVar(&f.rounds, "rounds", 2, "round cap for default or rounds mode")
	fs.IntVar(&f.maxConvergeRounds, "max-converge-rounds", 8, "safety cap when mode=converge")
	fs.IntVar(&f.deltaBPS, "delta-bps", 150, "convergence band in basis points (150 = 1.5%)")
	fs.IntVar(&f.maxRegressBPS, "max-regress-bps", 300, "max tolerated regression in basis points")
	fs.IntVar(&f.maxTokenRegressBPS, "max-token-regress-bps", 0, "max tolerated token regression in basis points")
	fs.BoolVar(&f.earlyStop, "early-stop", true, "stop early when delta stays within delta-bps")
	fs.BoolVar(&f.optimize, "optimize", true, "run optimization worker between baseline and compare")
	fs.StringVar(&f.evalSkills, "eval-skills", "touched", "scenario eval suites (touched|all|none|names)")
	fs.BoolVar(&f.saveBaseline, "save-baseline", true, "persist verified snapshot under state/benchmarks/")
	fs.BoolVar(&f.buildBase, "build-base", true, "compile pre-edit binaries for ABBA interleaving")
	fs.StringVar(&f.quiesceWait, "quiesce-wait", "60s", "bounded wait for an idle host before measuring")
	fs.StringVar(&f.opts.Format, "format", "tree", "output format (tree|text|json|stream)")
	fs.StringVar(&f.opts.Workdir, "workdir", "", "working directory (default: repo root)")
	fs.StringVar(&f.opts.PoolProfile, "pool-profile", "", "agent pool profile name")
	fs.StringVar(&f.opts.AgentType, "agent-type", "", "default roster agent type for worker stages")
	return fs
}

func runReviewBenchmarkLoop(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	var f benchRunFlags
	fs := newBenchRunFlagSet("review run --benchmark", &f)
	pos, code := verb.ParseFlags(fs, stripBenchmarkFlag(args), streams, verb.SubUsage(fs, "[targets...]"))
	if code != -1 {
		return code
	}
	if f.opts.Format != "text" && f.opts.Format != "tree" && f.opts.Format != "json" && f.opts.Format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code review run --benchmark: unsupported --format %q\n", f.opts.Format)
		return verb.ExitUsage
	}
	targets := strings.Join(mergeSubtreeArgs(f.targets, pos), ",")
	vars := benchWorkflowVars(f, targets)
	return executeWorkflowDoc(ctx, gb, workflow.BenchmarkProgram(), vars, f.opts, streams)
}

func benchWorkflowVars(f benchRunFlags, targets string) workflow.Vars {
	return workflow.Vars{
		"lang": f.lang, "targets": targets, "filter": f.filter, "bench_cmd": f.benchCmd,
		"verify_cmd": f.verifyCmd, "benchtime": f.benchtime, "count": f.count, "short": f.short,
		"mode": f.mode, "rounds": f.rounds, "max_converge_rounds": f.maxConvergeRounds,
		"delta_bps": f.deltaBPS, "max_regress_bps": f.maxRegressBPS, "track_tokens": f.trackTokens,
		"max_token_regress_bps": f.maxTokenRegressBPS, "profile": f.profile, "early_stop": f.earlyStop,
		"optimize": f.optimize, "eval_skills": f.evalSkills, "save_baseline": f.saveBaseline,
		"build_base": f.buildBase, "timeout": f.timeout, "quiesce_wait": f.quiesceWait,
	}
}

func runReviewBenchmarkAudit(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review audit --benchmark", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("benchmark", true, "run single-pass read-only benchmark baseline and hotspot audit")
	var base benchBaseFlags
	bindBenchBaseFlags(fs, &base)
	workdir := fs.String("workdir", "", "working directory (default: repo root)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, stripBenchmarkFlag(args), streams, verb.SubUsage(fs, "[targets...]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "review audit --benchmark", nil, *format); code != -1 {
		return code
	}
	callArgs := map[string]any{
		"lang": base.lang, "targets": strings.Join(mergeSubtreeArgs(base.targets, pos), ","), "filter": base.filter,
		"bench_cmd": base.benchCmd, "benchtime": base.benchtime, "count": base.count, "short": base.short,
		"track_tokens": base.trackTokens, "profile": base.profile, "timeout": base.timeout, "workdir": *workdir,
	}
	out, err := analyze.NewBenchTool(benchHostProbe).Call(ctx, callArgs)
	if err != nil {
		return verb.FailRuntime(streams, "review audit --benchmark", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, out)
	}
	writeBenchBaselineText(streams.Out, out)
	return verb.ExitOK
}

func writeBenchBaselineText(w io.Writer, out map[string]any) {
	fmt.Fprintf(w, "benchmark audit: lang=%v suite=%v count=%v geomean_ns=%.1f bytes=%v allocs=%v\n",
		out["lang"], out["suite"], out["bench_count"], out["geomean_ns_op"], out["total_bytes_op"], out["total_allocs_op"])
	if tok, ok := out["total_tokens_op"].(float64); ok && tok > 0 {
		fmt.Fprintf(w, "  tokens/op: %.1f\n", tok)
	}
	if out["lang"] == string(analyze.LangCLI) {
		writeCLITimings(w, out)
		return
	}
	for _, h := range stringSliceAny(out["hotspots"]) {
		fmt.Fprintf(w, "  hotspot: %s\n", h)
	}
	for _, c := range stringSliceAny(out["profile_cards"]) {
		fmt.Fprintf(w, "  profile: %s\n", c)
	}
}

// writeCLITimings lists every timed command, slowest first, with its median wall time and peak memory.
func writeCLITimings(w io.Writer, out map[string]any) {
	var rows []analyze.BenchMetric
	if raw, err := json.Marshal(out["metrics"]); err != nil || json.Unmarshal(raw, &rows) != nil {
		return
	}
	slices.SortStableFunc(rows, func(a, b analyze.BenchMetric) int { return cmp.Compare(b.MedianNsOp, a.MedianNsOp) })
	for _, m := range rows {
		fmt.Fprintf(w, "  %-18s %8.1f ms  %5d MB\n", m.Name, m.MedianNsOp/1e6, m.BytesPerOp>>20)
	}
	if skipped := stringSliceAny(out["skipped"]); len(skipped) > 0 {
		fmt.Fprintf(w, "  skipped (command failed): %s\n", strings.Join(skipped, ", "))
	}
}

func stringSliceAny(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return nil
	}
}
