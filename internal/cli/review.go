package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/graph"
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
	"base", "head", "author-family", "rounds", "bar", "level", "max-findings",
	"reviewers", "quorum", "families", "focus", "repo", "format", "shard-bytes",
	"resolution", "cite", "reason", "lane", "fix-lane", "pool", "max-iter", "next-files",
	"features", "max-lines", "max-bytes",
}

func reviewSpec() verb.Spec {
	return verb.Spec{
		Name:       "review",
		ValueFlags: reviewValueFlags,
		Commands: []verb.Command{
			{Name: "diff", Group: "INPUT", Summary: "list the committed file diffs, patch id and reviewer shards", Run: runReviewDiff},
			{Name: "simplify", Group: "INPUT", Summary: "report size, nesting, comment and Markdown findings on files", Run: runReviewSimplify},
			{Name: "verify", Group: "INPUT", Summary: "run touched-scope build, vet, graph, caps, markdown and mod checks concurrently", Run: runReviewVerify},
			{Name: "run", Group: "REVIEW", Summary: "static pre-pass plus other-family reviewers; prints the ledger", Run: runReviewLoop, Alias: "loop"},
			{Name: "fix", Group: "REVIEW", Summary: "reuse one review-fix worktree and dispatch async fixes (3-round cap)", Run: runReviewFix},
			{Name: "settle", Group: "REVIEW", Summary: "record a resolution for one open finding in the review ledger", Run: runReviewSettle},
			{Name: "reducers", Group: "REVIEW", Summary: "toggle turn-count and token-budget reducers (on|off|status)", Run: runReviewReducers},
		},
	}
}

func runReviewDiff(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("repo", "", "repository (default: the current checkout)")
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

const reviewSimplifyLine = "claude-code review simplify [<paths>...] [--base REF] [--repo R] [--format text|json]"

// runReviewSimplify checks named paths, or every file changed since the merge base with --base (tree included).
func runReviewSimplify(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review simplify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base", "main", "compare the working tree with the merge base of this ref and HEAD")
	repo := fs.String("repo", "", "repository (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(reviewSimplifyLine))
	if code != -1 {
		return code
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

type reviewLoopArgs struct {
	cfg          review.Config
	bar          string
	level        string
	reviewers    int
	familiesCSV  string
	focusCSV     string
	format       string
	asyncFix     bool
	checkOverlap bool
	nextFilesCSV string
	fixLane      string
	pool         string
}

func newReviewLoopFlagSet(a *reviewLoopArgs) *flag.FlagSet {
	fs := flag.NewFlagSet("review run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.cfg.Base, "base", "", "base commit (default: merge-base with main, else HEAD~1)")
	fs.StringVar(&a.cfg.Head, "head", "HEAD", "head commit (default: HEAD)")
	fs.StringVar(&a.cfg.AuthorFamily, "author-family", "", "author model family (default: claude)")
	fs.IntVar(&a.cfg.Rounds, "rounds", 1, "review rounds, 1..3 (default 1)")
	fs.StringVar(&a.bar, "bar", "", "fix bar severity (CRITICAL|HIGH|MEDIUM|LOW)")
	fs.StringVar(&a.level, "level", "", "alias for --bar (default HIGH+ inline; MEDIUM+ with --async-fix)")
	fs.IntVar(&a.cfg.MaxFindings, "max-findings", review.DefaultMaxFindings, "cap triaged findings (0 = uncapped)")
	fs.IntVar(&a.reviewers, "reviewers", 0, "number of other-family reviewers (default 1, 2 on security paths)")
	fs.IntVar(&a.cfg.Quorum, "quorum", 0, "minimum distinct judged families per shard")
	fs.BoolVar(&a.cfg.RequireAll, "require-all", false, "require every requested family to judge every shard")
	fs.StringVar(&a.familiesCSV, "families", "", "comma-separated reviewer families (e.g. gpt,gemini)")
	fs.StringVar(&a.focusCSV, "focus", "", "comma-separated lenses (correctness,bugs,security,perf,simplify,robustness)")
	fs.BoolVar(&a.cfg.NoLLM, "no-llm", false, "run pure-Go static pre-pass only without LLM reviewers")
	fs.BoolVar(&a.cfg.FinalPhase, "final", false, "run the one final verification round")
	fs.BoolVar(&a.asyncFix, "async-fix", false, "dispatch background fixes in one reused review-fix worktree if open findings remain")
	fs.BoolVar(&a.checkOverlap, "check-overlap", false, "hold async findings that overlap --next-files until that task lands (default false)")
	fs.StringVar(&a.nextFilesCSV, "next-files", "", "comma-separated next-task paths checked when --check-overlap is true")
	fs.StringVar(&a.fixLane, "fix-lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds 2..3")
	fs.StringVar(&a.pool, "pool", "", "routing pool for --async-fix dispatch")
	fs.StringVar(&a.cfg.Repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.format, "format", "text", "output format (text|tree|json|stream)")
	return fs
}

func runReviewLoop(ctx context.Context, args []string, streams verb.IO) int {
	var a reviewLoopArgs
	fs := newReviewLoopFlagSet(&a)
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if a.bar == "" && a.level == "" {
		if a.asyncFix {
			a.level = "MEDIUM+"
		} else {
			a.level = "HIGH+"
		}
	}
	sev, err := review.ParseSeverityBar(a.bar, a.level)
	if err != nil || len(pos) > 0 || (a.format != "text" && a.format != "tree" && a.format != "json" && a.format != "stream") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	a.cfg.Bar = sev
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
		out := buildReviewRunOut(ctx, rev, a.checkOverlap, verb.SplitCSV(a.nextFilesCSV), defaultGraphBackend())
		if out.BlockingCount == 0 && out.AsyncCount+out.HeldCount > 0 {
			return autoDispatchAsyncReviewFix(ctx, a, rev, streams)
		}
	}
	return code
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
			cfg.AuthorFamily = cmp.Or(os.Getenv("HARNESS_AUTHOR_FAMILY"), "claude")
		}
	} else {
		cfg, files, err = review.ResolveDefaults(ctx, repo, cfg)
		if err != nil {
			return subagents.Review{}, err
		}
		cfg.StaticFindings, cfg.Check = collectStaticReviewFindings(ctx, repo, files, gb, cfg.OnEvent)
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
	disp, reachable, err := newReviewDispatcher(ctx, reg, cfg.AuthorFamily, cfg.Families, want)
	if err != nil {
		return subagents.Review{}, err
	}
	cfg.Families, cfg.Exec = reachable, disp
	return review.Run(ctx, cfg)
}

// collectStaticReviewFindings runs quality caps, Markdown lint, and layer checks concurrently on changed files.
func collectStaticReviewFindings(
	ctx context.Context, repo string, files []string, gb GraphBackend, emit func(review.ReviewEvent),
) ([]subagents.Finding, *graph.CheckReport) {
	started := time.Now()
	var (
		wg       sync.WaitGroup
		simpOut  []subagents.Finding
		layerOut []subagents.Finding
		check    *graph.CheckReport
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		raw, err := review.SimplifyFindings(ctx, repo, files)
		if err != nil {
			simpOut = append(simpOut, subagents.Finding{
				Severity: status.SeverityMedium, File: repo, Line: 1,
				Claim: fmt.Sprintf("[static:simplify] check failed: %v", err),
			})
			return
		}
		for _, f := range raw {
			simpOut = append(simpOut, subagents.Finding{
				Severity: review.NormalizeStaticSeverity(f.Severity),
				File:     f.File, Line: max(f.Line, 1),
				Claim: fmt.Sprintf("[%s] %s", f.Rule, f.Message),
			})
		}
	}()
	go func() {
		defer wg.Done()
		layerOut, check = collectLayerViolations(ctx, repo, files, gb)
	}()
	wg.Wait()
	out := append(simpOut, layerOut...)
	if emit != nil {
		emit(review.ReviewEvent{
			Kind: "static_done", Stage: "static", Findings: len(out),
			ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond), At: time.Now().UTC(),
		})
	}
	return out, check
}

// reviewDispatcher reuses pre-resolved plans across all concurrent shard calls and applies strict JSON Schema.
type reviewDispatcher struct {
	reg   *drivers.Registry
	plans map[string]review.HoistedPlan
}

func newReviewDispatcher(
	ctx context.Context, reg *drivers.Registry, author string, explicit []string, want int,
) (reviewDispatcher, []string, error) {
	candidates := explicit
	if len(candidates) == 0 {
		candidates = []string{"gpt", "gemini", "claude"}
	}
	plans := map[string]review.HoistedPlan{}
	var reachable, failures []string
	normAuthor := review.NormalizeFamily(author)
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
		in, err := gateway.LoadPickInput(ctx, string(agent), gateway.ResolveFlags{Task: "code review", Runner: string(subagents.ReviewerRunner)})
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
		AgentType: agentType, Role: subagents.RoleReviewer,
		OutputSchema: review.ReviewOutputSchema(),
	})
	// The reviewer's own deadline goes into every error below, so the runner can tell a timeout from a bad reply.
	cause := ctx.Err()
	if err != nil {
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		return review.ReviewOutput{}, err
	}
	out := review.ReviewOutput{
		Text: res.Completion.Answer, Route: res.Completion.Route, Dispatch: res.Record.ID,
		Partial: res.Completion.Status != status.DispatchOK,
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

// stringList decodes either a JSON string array or a comma-separated string.
type stringList []string

func (s *stringList) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = verb.SplitCSV(raw)
	return nil
}

type reviewScopeIn struct {
	Repo         string     `json:"repo"`
	Base         string     `json:"base"`
	Head         string     `json:"head"`
	AuthorFamily string     `json:"author_family"`
	Reviewers    int        `json:"reviewers"`
	Families     stringList `json:"families"`
}

type reviewRunIn struct {
	Quorum       int        `json:"quorum"`
	RequireAll   bool       `json:"require_all"`
	Repo         string     `json:"repo"`
	Base         string     `json:"base"`
	Head         string     `json:"head"`
	AuthorFamily string     `json:"author_family"`
	Bar          string     `json:"bar"`
	Level        string     `json:"level"`
	MaxFindings  int        `json:"max_findings"`
	Reviewers    int        `json:"reviewers"`
	Families     stringList `json:"families"`
	Focus        stringList `json:"focus"`
	Rounds       int        `json:"rounds"`
	NoLLM        bool       `json:"no_llm"`
	Final        bool       `json:"final"`
	CheckOverlap bool       `json:"check_overlap"`
	NextFiles    stringList `json:"next_files"`
}

func registerReviewBuiltins(reg *workflow.Registry, gb GraphBackend) {
	cache := review.NewPreflightCache()
	workflow.RegisterTyped(reg, "review.scope", "compute patch id, changed files, static pre-pass findings, and reviewers",
		func(ctx context.Context, in reviewScopeIn) (review.ScopeOut, error) {
			return runReviewScopeBuiltin(ctx, in, gb, cache)
		})
	workflow.RegisterTyped(reg, "review.triage", "deduplicate, severity-filter, and cap review findings into one verdict",
		func(ctx context.Context, in review.TriageIn) (review.TriageOut, error) {
			return runReviewTriageBuiltin(ctx, in, gb)
		})
	workflow.RegisterTyped(reg, "review.stamp", "write advisory refs/lanes-review/<patch-id> receipt for a SHIP ledger",
		runReviewStampBuiltin)
	workflow.RegisterTyped(reg, "review.run", "run single-pass static pre-pass + parallel other-family review",
		func(ctx context.Context, in reviewRunIn) (review.RunOut, error) {
			return runReviewRunBuiltin(ctx, in, gb, cache)
		})
	workflow.RegisterTyped(reg, "review.async_loop",
		"spawn detached single-agent review-fix loop in one reused worktree without blocking sequential tasks",
		runReviewAsyncLoopBuiltin)
}

func runReviewScopeBuiltin(
	ctx context.Context, in reviewScopeIn, gb GraphBackend, cache *review.PreflightCache,
) (review.ScopeOut, error) {
	repo, err := resolveRepoOrErr(in.Repo)
	if err != nil {
		return review.ScopeOut{}, err
	}
	cfg, files, err := review.ResolveDefaults(ctx, repo, review.Config{
		Repo: repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily, Families: in.Families,
	})
	if err != nil {
		return review.ScopeOut{}, err
	}
	key, headSHA := review.PreflightCacheKey(ctx, repo, cfg.Base, cfg.Head)
	if cached := cache.Get(key); cached != nil {
		return scopeOutFromPreflight(cached, in, cfg.AuthorFamily), nil
	}
	var (
		wg      sync.WaitGroup
		patchID string
		patchEr error
		static  []subagents.Finding
		check   *graph.CheckReport
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		patchID, patchEr = gitx.PatchID(ctx, repo, cfg.Base, cfg.Head)
	}()
	go func() {
		defer wg.Done()
		static, check = collectStaticReviewFindings(ctx, repo, files, gb, nil)
	}()
	wg.Wait()
	if patchEr != nil {
		return review.ScopeOut{}, patchEr
	}
	pre := &review.Preflight{
		Repo: repo, Base: cfg.Base, Head: cfg.Head, HeadSHA: headSHA,
		PatchID: patchID, Files: verb.NonNilSlice(files), StaticFindings: verb.NonNilSlice(static), Check: check,
	}
	cache.Put(key, pre)
	return scopeOutFromPreflight(pre, in, cfg.AuthorFamily), nil
}

func scopeOutFromPreflight(pre *review.Preflight, in reviewScopeIn, author string) review.ScopeOut {
	want := review.ResolveReviewerCount(in.Reviewers, in.Families, pre.Files)
	reviewers := verb.NonNilSlice(review.SelectScopeReviewers(in.Families, author, want))
	return review.ScopeOut{
		PatchID: pre.PatchID, Base: pre.Base, Head: pre.Head,
		Files: pre.Files, Reviewers: reviewers, StaticFindings: pre.StaticFindings,
	}
}

func runReviewTriageBuiltin(ctx context.Context, in review.TriageIn, gb GraphBackend) (review.TriageOut, error) {
	bar, err := review.ParseSeverityBar(in.Bar, in.Level)
	if err != nil {
		return review.TriageOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = review.DefaultMaxFindings
	}
	repo, _ := resolveRepoOrErr(in.Repo)
	triaged := verb.NonNilSlice(review.TriageAndVerifyInRepo(
		ctx, review.OpenOptInJev(paths.StateDir()), repo, in.Head, in.Findings, bar, maxF,
	))
	verdict, open := review.VerdictFromFindings(triaged, bar)
	split := review.SplitFindingsWithOverlap(ctx, review.OverlapInput{
		Enabled: in.CheckOverlap, Repo: repo, Findings: triaged, Bar: bar, NextFiles: in.NextFiles, Querier: gb,
	})
	stop := "clean"
	if len(split.Blocking) > 0 {
		stop = "handover"
	} else if len(split.Async)+len(split.Held) > 0 {
		stop = "async_loop"
	}
	return review.TriageOut{
		Verdict: verdict, Findings: triaged, OpenCount: open,
		BlockingCount: len(split.Blocking), AsyncCount: len(split.Async),
		OverlapChecked: in.CheckOverlap, HeldCount: len(split.Held), OverlappingFiles: split.OverlappingFiles,
		Unblocked: len(split.Blocking) == 0, LoopCompleted: open == 0,
		Stop: stop, Converged: verdict == string(status.ReviewShip) && open == 0,
	}, nil
}

func runReviewStampBuiltin(ctx context.Context, in review.StampIn) (review.StampOut, error) {
	repo, err := resolveRepoOrErr(in.Repo)
	if err != nil {
		return review.StampOut{}, err
	}
	if strings.TrimSpace(in.PatchID) == "" {
		return review.StampOut{}, errors.New("review.stamp requires patch_id")
	}
	ref, err := review.Stamp(ctx, paths.StateDir(), repo, in.PatchID)
	if err != nil {
		return review.StampOut{}, err
	}
	return review.StampOut{Ref: ref, PatchID: in.PatchID, Verdict: string(status.ReviewShip)}, nil
}

func runReviewRunBuiltin(
	ctx context.Context, in reviewRunIn, gb GraphBackend, cache *review.PreflightCache,
) (review.RunOut, error) {
	bar, err := review.ParseSeverityBar(in.Bar, in.Level)
	if err != nil {
		return review.RunOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = review.DefaultMaxFindings
	}
	cfg := review.Config{
		Repo: in.Repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily,
		Bar: bar, MaxFindings: maxF, Families: in.Families, Focus: in.Focus,
		Quorum: in.Quorum, RequireAll: in.RequireAll,
		Rounds: in.Rounds, NoLLM: in.NoLLM, FinalPhase: in.Final,
		ReviewerTimeout: review.ReviewerTimeSlow, // the longest typed reviewer time; RunReview applies each agent's own
		Limiter:         workflow.LimiterFromContext(ctx),
		OnEvent: func(ev review.ReviewEvent) {
			workflow.EmitEvent(ctx, workflow.StreamEvent{
				Kind:      workflow.EventStageDelta,
				Stage:     cmp.Or(ev.Stage, "review"),
				Delta:     review.FormatEventDelta(ev),
				ElapsedMS: ev.ElapsedMS,
				Error:     ev.Error,
				At:        ev.At,
			})
		},
	}
	var pre *review.Preflight
	if repo, repoErr := resolveRepoOrErr(in.Repo); repoErr == nil && in.Base != "" {
		key, _ := review.PreflightCacheKey(ctx, repo, in.Base, in.Head)
		pre = cache.Get(key)
	}
	rev, err := execReviewLoopWith(ctx, cfg, in.Reviewers, gb, pre)
	if err != nil {
		return review.RunOut{}, err
	}
	return buildReviewRunOut(ctx, rev, in.CheckOverlap, in.NextFiles, gb), nil
}

func buildReviewRunOut(
	ctx context.Context, rev subagents.Review, checkOverlap bool, nextFiles []string, gb GraphBackend,
) review.RunOut {
	out := review.RunOut{
		ID: string(rev.ID), Verdict: string(status.ReviewUnjudged),
		Findings: []subagents.Finding{}, Review: rev,
	}
	if n := len(rev.Rounds); n > 0 {
		last := rev.Rounds[n-1]
		out.PatchID = last.ReviewedPatchID
		out.Verdict = string(last.Verdict)
		out.Findings = verb.NonNilSlice(last.Findings)
		split := review.SplitFindingsWithOverlap(ctx, review.OverlapInput{
			Enabled: checkOverlap, Repo: rev.Repo, Findings: last.Findings, Bar: rev.Bar, NextFiles: nextFiles, Querier: gb,
		})
		out.BlockingCount = len(split.Blocking)
		out.AsyncCount = len(split.Async)
		out.OverlapChecked = checkOverlap
		out.HeldCount = len(split.Held)
		out.OverlappingFiles = split.OverlappingFiles
		out.OpenCount = out.BlockingCount + out.AsyncCount + out.HeldCount
		out.Unblocked = out.BlockingCount == 0
		out.LoopCompleted = out.OpenCount == 0
		out.Converged = out.Verdict == string(status.ReviewShip) && out.OpenCount == 0
	}
	return out
}

func collectLayerViolations(ctx context.Context, repo string, files []string, gb GraphBackend) ([]subagents.Finding, *graph.CheckReport) {
	if gb == nil || len(files) == 0 {
		return nil, nil
	}
	res, err := gb.Query(ctx, graph.Query{Op: graph.OpCheck, Root: repo}.Normalized())
	if noRules := (*graph.NoRulesError)(nil); errors.As(err, &noRules) {
		return nil, nil // the review context notes the skipped layer check
	}
	if err != nil {
		return []subagents.Finding{{
			Severity: status.SeverityMedium, File: repo, Line: 1,
			Claim: fmt.Sprintf("[static:layers] check failed: %v", err),
		}}, nil
	}
	if res.Check == nil {
		return nil, nil
	}
	changed := map[string]bool{}
	for _, f := range files {
		changed[filepath.ToSlash(f)] = true
	}
	var out []subagents.Finding
	for _, v := range res.Check.Violations {
		rel := filepath.ToSlash(v.File)
		if rel != "" && !changed[rel] {
			continue
		}
		out = append(out, subagents.Finding{
			Severity: status.SeverityHigh, File: cmp.Or(rel, string(v.From)), Line: max(v.Line, 1),
			Claim: fmt.Sprintf("[layer:%s] %s (%s) -> %s (%s)", v.Kind, v.From, v.FromLayer, v.To, v.ToLayer),
		})
	}
	return out, res.Check
}
