package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/review"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

// NewReviewVerb returns the top-level "review" verb: patch assembly, single-pass review, and finding settlement.
func NewReviewVerb() verb.Verb {
	return verb.FromSpec("assemble a review diff; run single-pass static+LLM review; settle findings", reviewSpec)
}

var reviewValueFlags = []string{
	"base", "head", "author-family", "rounds", "bar", "max-findings",
	"reviewers", "quorum", "families", "focus", "root", "format", "shard-bytes",
	"resolution", "cite", "reason", "lane", "fix-lane", "pool", "max-iter", "next-files",
	"features", "max-lines", "max-bytes", "depth", "tag", "max-lanes", "max-async-rounds",
	"lang", "targets", "filter", "bench-cmd", "verify-cmd", "benchtime", "count", "mode",
	"max-converge-rounds", "delta-bps", "max-regress-bps", "max-token-regress-bps",
	"profile", "eval-skills", "timeout", "quiesce-wait", "workdir", "pool-profile", "agent-type",
}

func reviewSpec() verb.Spec {
	return verb.Spec{
		Name:       "review",
		ValueFlags: reviewValueFlags,
		Commands: []verb.Command{
			{Name: "audit", Group: "REVIEW", Summary: "audit a plan, SKILL.md, tech-debt hotspots, or --benchmark baseline", Run: runReviewAudit},
			{Name: "diff", Group: "INPUT", Summary: "list the committed file diffs, patch id and reviewer shards", Run: runReviewDiff},
			{Name: "simplify", Group: "INPUT", Summary: "report size, nesting, comment and Markdown findings (or --doc-sweep)", Run: runReviewSimplify},
			{Name: "verify", Group: "INPUT", Summary: "run touched-scope build, vet, graph, caps, markdown and mod checks concurrently", Run: runReviewVerify},
			{Name: "run", Group: "REVIEW", Summary: "static+LLM review (--fix for blocking+async loop, --benchmark for bench loop)", Run: runReviewLoop},
			{Name: "fix", Group: "REVIEW", Summary: "reuse one review-fix worktree and dispatch async fixes (3-round cap)", Run: runReviewFix},
			{Name: "settle", Group: "REVIEW", Summary: "record a resolution for one open finding in the review ledger", Run: runReviewSettle},
			{Name: "reducers", Group: "REVIEW", Summary: "toggle turn-count and token-budget reducers (on|off|status)", Run: runReviewReducers},
		},
	}
}

func runReviewDiff(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("root", "", "checkout root (default: the current checkout)")
	withContext := fs.Bool("context", false, "add graph context per file")
	shardBytes := fs.Int("shard-bytes", review.DefaultShardBytes, "patch bytes per reviewer shard")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<base>..<head>"))
	if code != -1 {
		return code
	}
	base, head, ok := strings.Cut(strings.Join(pos, ""), "..")
	if len(pos) != 1 || !ok || base == "" || head == "" || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<base>..<head>"))
		return verb.ExitUsage
	}
	seed := review.DiffReport{Repo: *repo, Base: base, Head: head}
	report, err := buildReviewDiff(ctx, seed, *withContext, *shardBytes)
	if err != nil {
		return verb.FailRuntime(streams, "review diff", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	formatReviewDiffText(streams.Out, report)
	return verb.ExitOK
}

func buildReviewDiff(
	ctx context.Context, r review.DiffReport, withContext bool, shardBytes int,
) (review.DiffReport, error) {
	repo, err := planRepoRoot(r.Repo)
	if err != nil {
		return r, err
	}
	r.Repo = repo
	if r.PatchID, err = gitx.PatchID(ctx, repo, r.Base, r.Head); err != nil {
		return r, err
	}
	if withContext {
		rc, err := review.BuildContext(ctx, defaultGraphBackend(), repo, r.Base, r.Head)
		if err != nil {
			return r, err
		}
		r.Context = &rc
		for _, fc := range rc.Files {
			r.Files = append(r.Files, fc.Diff)
		}
	} else if r.Files, err = review.Collect(ctx, repo, r.Base, r.Head); err != nil {
		return r, err
	}
	r.Files = verb.NonNilSlice(r.Files)
	r.Shards = verb.NonNilSlice(review.Shard(r.Files, shardBytes))
	return r, nil
}

func formatReviewDiffText(w io.Writer, r review.DiffReport) {
	fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("%s..%s  patch: %s", r.Base, r.Head, r.PatchID), 80))
	added, removed := 0, 0
	for i, f := range r.Files {
		added, removed = added+f.Added, removed+f.Removed
		path := cmp.Or(f.NewPath, f.OldPath)
		line := fmt.Sprintf("  %s %-44s +%d -%d", f.Status, path, f.Added, f.Removed)
		if r.Context != nil {
			fc := r.Context.Files[i]
			line += fmt.Sprintf("  callers=%d impl=%d", len(fc.Callers), len(fc.Implementers))
		}
		fmt.Fprintln(w, textx.Truncate(line, 80))
	}
	fmt.Fprintf(w, "files: %d  +%d -%d  shards: %d\n", len(r.Files), added, removed, len(r.Shards))
	if r.Context != nil {
		formatNotes(w, r.Context.Notes)
	}
}

const reviewSimplifyLine = "claude-code review simplify [<paths>...] [--base REF] [--root R] [--doc-sweep [--fix] [--land]] [--format text|json]"

// runReviewSimplify checks named paths, or every file changed since the merge base with --base (tree included).
func runReviewSimplify(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review simplify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base", "main", "compare the working tree with the merge base of this ref and HEAD")
	repo := fs.String("root", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	docSweep := fs.Bool("doc-sweep", false, "run codegraph-expanded comment/docstring scan (or cleanup with --fix)")
	fix := fs.Bool("fix", false, "run multi-lane doc-sweep cleanup workflow when --doc-sweep is set")
	land := fs.Bool("land", false, "fast-forward verified doc-sweep collector when --doc-sweep --fix is set")
	depth := fs.Int("depth", 1, "codegraph expansion depth when --doc-sweep is set")
	tag := fs.String("tag", "DOC_SWEEP", "custom [TAG] for retained memory report entries")
	maxLanes := fs.Int("max-lanes", 4, "max concurrent lanes when --doc-sweep --fix is set")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(reviewSimplifyLine))
	if code != -1 {
		return code
	}
	if *docSweep {
		return runReviewSimplifyDocSweep(ctx, *repo, *base, *format, *tag, *depth, *maxLanes, *fix || *land, *land, pos, streams)
	}
	if code := verb.CheckTextJSON(streams, "review simplify", nil, *format); code != -1 {
		return code
	}
	root, err := planRepoRoot(*repo)
	if err != nil {
		return verb.FailRuntime(streams, "review simplify", err)
	}
	report := review.SimplifyReport{Schema: 1, Repo: root, Files: pos}
	if len(pos) == 0 {
		report.Base = *base
		if report.Files, err = review.ChangedSinceBase(ctx, root, *base); err != nil {
			return verb.FailRuntime(streams, "review simplify", err)
		}
	}
	report.Files = verb.NonNilSlice(report.Files)
	if report.Findings, err = review.SimplifyFindings(ctx, root, report.Files); err != nil {
		return verb.FailRuntime(streams, "review simplify", err)
	}
	report.Findings = verb.NonNilSlice(report.Findings)
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "files: %d  findings: %d\n", len(report.Files), len(report.Findings))
	for _, f := range report.Findings {
		line := fmt.Sprintf("  %s:%d  %s [%s] %s", f.File, f.Line, f.Rule, f.Severity, f.Message)
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

func runReviewSimplifyDocSweep(
	ctx context.Context, repo, base, format, tag string, depth, maxLanes int, runFix, land bool,
	pos []string, streams verb.IO,
) int {
	root, err := planRepoRoot(repo)
	if err != nil {
		return verb.FailRuntime(streams, "review simplify", err)
	}
	diffArg := ""
	if len(pos) == 0 {
		if mb, mbErr := gitx.MergeBase(ctx, root, base, "HEAD"); mbErr == nil && mb != "" {
			diffArg = mb + "..HEAD"
		}
	}
	return dispatchCleanDocSweep(ctx, defaultGraphBackend(), cleanDocSweepArgs{
		dryRun: !runFix, diffRef: diffArg, depth: depth, maxLanes: maxLanes, tag: tag,
		land: land, evalSkills: "codegraph,problem-solving", format: format, workdir: root, pos: pos,
	}, streams)
}

type reviewLoopArgs struct {
	cfg            review.Config
	bar            string
	reviewers      int
	familiesCSV    string
	focusCSV       string
	format         string
	fix            bool
	maxAsyncRounds int
	asyncFix       bool
	checkOverlap   bool
	nextFilesCSV   string
	fixLane        string
	pool           string
}

func newReviewLoopFlagSet(a *reviewLoopArgs) *flag.FlagSet {
	fs := flag.NewFlagSet("review run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.cfg.Base, "base", "", "base commit (default: merge-base with main, else HEAD~1)")
	fs.StringVar(&a.cfg.Head, "head", "HEAD", "head commit (default: HEAD)")
	fs.StringVar(&a.cfg.AuthorFamily, "author-family", "", "author model family (default: claude)")
	fs.IntVar(&a.cfg.Rounds, "rounds", 1, "review rounds, 1..3 (default 1)")
	fs.StringVar(&a.bar, "bar", "", "fix bar (CRITICAL|HIGH+|MEDIUM+|LOW; default HIGH+, MEDIUM+ with --async-fix)")
	fs.IntVar(&a.cfg.MaxFindings, "max-findings", review.DefaultMaxFindings, "cap triaged findings (0 = uncapped)")
	fs.IntVar(&a.reviewers, "reviewers", 0, "number of other-family reviewers (default 1, 2 on security paths)")
	fs.IntVar(&a.cfg.Quorum, "quorum", 0, "minimum distinct judged families per shard")
	fs.BoolVar(&a.cfg.RequireAll, "require-all", false, "require every requested family to judge every shard")
	fs.StringVar(&a.familiesCSV, "families", "", "comma-separated reviewer families (e.g. gpt,gemini)")
	fs.StringVar(&a.focusCSV, "focus", "", "comma-separated lenses (correctness,bugs,security,perf,simplify,robustness)")
	fs.BoolVar(&a.cfg.NoLLM, "no-llm", false, "run pure-Go static pre-pass only without LLM reviewers")
	fs.BoolVar(&a.cfg.FinalPhase, "final", false, "run the one final verification round")
	fs.Bool("benchmark", false, "run the Go benchmark optimization, profiling, and regression loop")
	fs.BoolVar(&a.fix, "fix", false, "fix blocking bugs inline and hand MEDIUM findings to the async loop")
	fs.IntVar(&a.maxAsyncRounds, "max-async-rounds", 3, "async MEDIUM fix loop rounds when --fix is set")
	fs.BoolVar(&a.asyncFix, "async-fix", false, "dispatch background fixes in one reused review-fix worktree if open findings remain")
	fs.BoolVar(&a.checkOverlap, "check-overlap", false, "hold async findings that overlap --next-files until that task lands (default false)")
	fs.StringVar(&a.nextFilesCSV, "next-files", "", "comma-separated next-task paths checked when --check-overlap is true")
	fs.StringVar(&a.fixLane, "fix-lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds 2..3")
	fs.StringVar(&a.pool, "pool", "", "routing pool for the reviewers and fix dispatches")
	fs.StringVar(&a.cfg.Repo, "root", "", "checkout root (default: the current checkout)")
	fs.StringVar(&a.format, "format", "text", "output format (text|tree|json|stream)")
	return fs
}

func runReviewLoop(ctx context.Context, args []string, streams verb.IO) int {
	if hasBenchmarkFlag(args) {
		return runReviewBenchmarkLoop(ctx, defaultGraphBackend(), args, streams)
	}
	var a reviewLoopArgs
	fs := newReviewLoopFlagSet(&a)
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if a.fix {
		return runReviewEvaluateWorkflow(ctx, a, pos, streams)
	}
	if a.bar == "" {
		if a.asyncFix {
			a.bar = "MEDIUM+"
		} else {
			a.bar = "HIGH+"
		}
	}
	sev, err := review.ParseSeverityBar(a.bar)
	if err != nil || len(pos) > 0 || (a.format != "text" && a.format != "tree" && a.format != "json" && a.format != "stream") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	a.cfg.Bar, a.cfg.Pool = sev, route.Pool(a.pool)
	a.cfg.Families = verb.SplitCSV(a.familiesCSV)
	a.cfg.Focus = verb.SplitCSV(a.focusCSV)
	if a.format == "stream" {
		a.cfg.OnEvent = review.NewStreamEmitter(streams.Out)
	}
	rev, err := execReviewLoop(ctx, a.cfg, a.reviewers)
	if err != nil {
		return verb.FailRuntime(streams, "review", err)
	}
	code = finishReviewOutput(streams, a.format, rev)
	if code != verb.ExitOK && a.asyncFix {
		out := review.BuildRunOut(ctx, rev, a.checkOverlap, verb.SplitCSV(a.nextFilesCSV), defaultGraphBackend())
		if out.BlockingCount == 0 && out.AsyncCount+out.HeldCount > 0 {
			return autoDispatchAsyncReviewFix(ctx, a, rev, streams)
		}
	}
	return code
}

func runReviewEvaluateWorkflow(ctx context.Context, a reviewLoopArgs, pos []string, streams verb.IO) int {
	if len(pos) > 0 || (a.format != "text" && a.format != "tree" && a.format != "json" && a.format != "stream") {
		fmt.Fprintln(streams.Err, "claude-code review run --fix: unexpected arguments or unsupported --format")
		return verb.ExitUsage
	}
	reviewers := a.reviewers
	if reviewers <= 0 {
		reviewers = 1
	}
	vars := workflow.Vars{
		"base": a.cfg.Base, "head": cmp.Or(a.cfg.Head, "HEAD"), "bar": cmp.Or(a.bar, "MEDIUM+"),
		"max_findings": a.cfg.MaxFindings, "reviewers": reviewers, "focus": a.focusCSV,
		"families": a.familiesCSV, "pool": a.pool,
		"no_llm": a.cfg.NoLLM, "fix": true, "max_async_rounds": a.maxAsyncRounds,
		"check_overlap": a.checkOverlap, "next_files": a.nextFilesCSV,
	}
	opts := workflow.RunOpts{Format: a.format, Workdir: a.cfg.Repo, PoolProfile: a.pool}
	if a.cfg.Rounds > 1 {
		opts.MaxIter = a.cfg.Rounds
	}
	return executeWorkflowDoc(ctx, defaultGraphBackend(), review.EvaluateProgram(), vars, opts, streams)
}

func finishReviewOutput(streams verb.IO, format string, rev subagents.Review) int {
	switch format {
	case "json":
		if code := verb.WriteJSONExit(streams, rev); code != verb.ExitOK {
			return code
		}
	case "stream":
		review.WriteStreamFinal(streams.Out, rev)
	case "tree":
		review.RenderReviewTree(streams.Out, rev)
	default:
		review.FormatText(streams.Out, rev)
	}
	if n := len(rev.Rounds); n == 0 || rev.Rounds[n-1].Verdict != status.ReviewShip {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func execReviewLoop(ctx context.Context, cfg review.Config, wantReviewers int) (subagents.Review, error) {
	return execReviewLoopWith(ctx, cfg, wantReviewers, nil, nil)
}

func execReviewLoopWith(
	ctx context.Context, cfg review.Config, wantReviewers int, gb GraphBackend, pre *review.Preflight,
) (subagents.Review, error) {
	repo, err := planRepoRoot(cfg.Repo)
	if err != nil {
		return subagents.Review{}, err
	}
	if gb == nil {
		gb = defaultGraphBackend()
	}
	var files []string
	if pre != nil && pre.Repo == repo && pre.Base == cfg.Base && pre.Head == cfg.Head {
		files = pre.Files
		cfg.StaticFindings, cfg.Check = pre.StaticFindings, pre.Check
		if cfg.AuthorFamily == "" {
			cfg.AuthorFamily = cmp.Or(os.Getenv("CLAUDE_CODE_AUTHOR_FAMILY"), "claude")
		}
	} else {
		cfg, files, err = review.ResolveDefaults(ctx, repo, cfg)
		if err != nil {
			return subagents.Review{}, err
		}
		cfg.StaticFindings, cfg.Check = review.CollectStaticAt(ctx, repo, cfg.Head, files, gb, cfg.OnEvent)
	}
	cfg.Repo, cfg.StateDir, cfg.Querier = repo, paths.StateDir(), gb
	if cfg.Jev == nil {
		cfg.Jev = review.OpenOptInJev(cfg.StateDir)
	}
	if cfg.NoLLM {
		return review.Run(ctx, cfg)
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return subagents.Review{}, err
	}
	defer closeReg()
	want := max(cfg.Quorum, review.ResolveReviewerCount(wantReviewers, cfg.Families, files))
	cfg.Requested = want
	disp, reachable, err := newReviewDispatcher(ctx, reg, cfg, want)
	if err != nil {
		return subagents.Review{}, err
	}
	cfg.Families, cfg.Exec = reachable, disp
	return review.Run(ctx, cfg)
}

// reviewDispatcher reuses pre-resolved plans across all concurrent shard calls and applies strict JSON Schema.
type reviewDispatcher struct {
	reg   *drivers.Registry
	plans map[string]review.HoistedPlan
}

func newReviewDispatcher(
	ctx context.Context, reg *drivers.Registry, cfg review.Config, want int,
) (reviewDispatcher, []string, error) {
	candidates := cfg.Families
	if len(candidates) == 0 {
		candidates = []string{"gpt", "gemini", "claude"}
	}
	plans := map[string]review.HoistedPlan{}
	var reachable, failures []string
	normAuthor := review.NormalizeFamily(cfg.AuthorFamily)
	for _, fam := range candidates {
		norm := review.NormalizeFamily(fam)
		if _, selected := plans[norm]; selected || norm == "" || norm == normAuthor {
			continue
		}
		agent, ok := review.FamilyAgents[norm]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: unknown family", norm))
			continue
		}
		in, err := gateway.LoadPickInput(ctx, string(agent), gateway.ResolveFlags{
			Task: "code review", Runner: string(route.RunnerPi), Pool: string(cfg.Pool),
		})
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", norm, err))
			continue
		}
		plan, err := pick.Plan(in)
		if err != nil || len(plan.Hops) == 0 {
			failures = append(failures, fmt.Sprintf("%s: no reachable route", norm))
			continue
		}
		plans[norm] = review.HoistedPlan{Plan: plan, Catalog: in.Catalog}
		reachable = append(reachable, norm)
		if want > 0 && len(reachable) >= want {
			break
		}
	}
	if len(reachable) == 0 {
		return reviewDispatcher{}, nil, fmt.Errorf("no reachable reviewer families (%s)", strings.Join(failures, "; "))
	}
	return reviewDispatcher{reg: reg, plans: plans}, reachable, nil
}

// RunReview runs one reviewer that fixes what it confirms, and joins its own deadline into every error.
func (d reviewDispatcher) RunReview(ctx context.Context, p review.ReviewPrompt) (review.ReviewOutput, error) {
	hoisted, ok := d.plans[p.Family]
	if !ok {
		return review.ReviewOutput{}, fmt.Errorf("no hoisted plan for reviewer family %q", p.Family)
	}
	prompt := p.Instructions + "\n\n" + p.Context
	plan := review.WithPlanEffort(hoisted.Plan, review.PromptEffort(p))
	ctx, cancel := context.WithTimeout(ctx, review.ReviewerTime(plan))
	defer cancel()
	agentType := ""
	if len(plan.Hops) > 0 {
		agentType = string(plan.Hops[0].Route.Agent)
	}
	res, err := agents.RunDispatch(ctx, d.reg, agents.DispatchRun{
		Plan: plan, Workdir: p.Repo, Prompt: prompt,
		AgentType: agentType, Role: subagents.RoleReviewer, Tools: true,
		OutputSchema: review.ReviewOutputSchema(),
	})
	cause := ctx.Err()
	if err != nil {
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		return review.ReviewOutput{Usage: res.Completion.Usage}, err
	}
	out := review.ReviewOutput{
		Text: res.Completion.Answer, Route: res.Completion.Route, Dispatch: res.Record.ID,
		Partial: res.Completion.Status != status.DispatchOK, Usage: res.Completion.Usage, Changed: res.Completion.Changed,
	}
	if hoisted.Catalog != nil {
		if meta, ok := hoisted.Catalog.Lookup(out.Route.Model); ok {
			out.Family = meta.Family
		}
	}
	if out.Partial && (res.Completion.Error != "" || cause != nil) {
		err = fmt.Errorf("review dispatch %s: %s", res.Record.ID, cmp.Or(res.Completion.Error, "cut short"))
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		return out, err
	}
	return out, nil
}

const reviewSettleLine = "claude-code review settle <patch-id> <finding-id>... --resolution fix|contest|escalate|techdebt [--cite file:line] --reason <text> [--format text|json]"

func runReviewSettle(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review settle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	res := fs.String("resolution", "", "resolution (fix|contest|escalate|techdebt)")
	cite := fs.String("cite", "", "repository-relative file:line citation (required for contest)")
	reason := fs.String("reason", "", "non-empty justification for this resolution")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(reviewSettleLine))
	if code != -1 {
		return code
	}
	if len(pos) < 2 || *res == "" || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.UsageLine(reviewSettleLine))
		return verb.ExitUsage
	}
	var settled []subagents.Finding
	for _, id := range pos[1:] {
		one, err := review.SettleInLedger(paths.StateDir(), pos[0], id, status.Resolution(*res), *cite, *reason)
		if err != nil {
			err = fmt.Errorf("%s (settled %d of %d before it): %w", id, len(settled), len(pos)-1, err)
			return verb.FailRuntime(streams, "review settle", err)
		}
		settled = append(settled, one)
	}
	if *format == "json" && len(settled) == 1 {
		return verb.WriteJSONExit(streams, settled[0])
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, settled)
	}
	for _, one := range settled {
		fmt.Fprintf(streams.Out, "settled %s [%s] %s (%s)\n", one.ID, one.Severity, one.Resolution, one.Reason)
	}
	return verb.ExitOK
}
