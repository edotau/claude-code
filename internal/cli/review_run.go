package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/review/loop"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
)

const defaultReviewMaxFindings = 10

type reviewLoopArgs struct {
	cfg         loop.Config
	bar         string
	level       string
	reviewers   int
	familiesCSV string
	focusCSV    string
	format      string
}

func newReviewLoopFlagSet(a *reviewLoopArgs) *flag.FlagSet {
	fs := flag.NewFlagSet("review run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.cfg.Base, "base", "", "base commit (default: merge-base with main, else HEAD~1)")
	fs.StringVar(&a.cfg.Head, "head", "HEAD", "head commit (default: HEAD)")
	fs.StringVar(&a.cfg.AuthorFamily, "author-family", "", "author model family (default: claude)")
	fs.IntVar(&a.cfg.Rounds, "rounds", 1, "review rounds, 1..3 (default 1)")
	fs.StringVar(&a.bar, "bar", "", "fix bar severity (CRITICAL|HIGH|MEDIUM|LOW)")
	fs.StringVar(&a.level, "level", "", "alias for --bar (CRITICAL|HIGH+|MEDIUM+|all)")
	fs.IntVar(&a.cfg.MaxFindings, "max-findings", defaultReviewMaxFindings, "cap triaged findings (0 = uncapped)")
	fs.IntVar(&a.reviewers, "reviewers", 0, "number of other-family reviewers (default 1, 2 on security paths)")
	fs.StringVar(&a.familiesCSV, "families", "", "comma-separated reviewer families (e.g. gpt,gemini)")
	fs.StringVar(&a.focusCSV, "focus", "", "comma-separated lenses (correctness,bugs,security,perf,simplify,robustness)")
	fs.BoolVar(&a.cfg.NoLLM, "no-llm", false, "run pure-Go static pre-pass only without LLM reviewers")
	fs.BoolVar(&a.cfg.FinalPhase, "final", false, "run the one final verification round")
	fs.StringVar(&a.cfg.Repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.format, "format", "text", "output format (text|tree|json|stream)")
	return fs
}

func parseSeverityBar(bar, level string) (status.Severity, error) {
	raw := firstNonEmpty(level, bar)
	if raw == "" {
		return status.SeverityMedium, nil
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return status.SeverityCritical, nil
	case "HIGH", "HIGH+":
		return status.SeverityHigh, nil
	case "MEDIUM", "MEDIUM+":
		return status.SeverityMedium, nil
	case "LOW", "ALL":
		return status.SeverityLow, nil
	default:
		return "", fmt.Errorf("unknown severity level %q", raw)
	}
}

func runReviewLoop(ctx context.Context, args []string, streams IO) int {
	var a reviewLoopArgs
	fs := newReviewLoopFlagSet(&a)
	pos, code := parseFlags(fs, args, streams, subUsage(fs, ""))
	if code != -1 {
		return code
	}
	sev, err := parseSeverityBar(a.bar, a.level)
	if err != nil || len(pos) > 0 || (a.format != "text" && a.format != "tree" && a.format != "json" && a.format != "stream") {
		paintUsage(streams.Err, subUsage(fs, ""))
		return ExitUsage
	}
	a.cfg.Bar = sev
	a.cfg.Families = splitCSV(a.familiesCSV)
	a.cfg.Focus = splitCSV(a.focusCSV)
	if a.format == "stream" {
		a.cfg.OnEvent = newReviewStreamEmitter(streams.Out)
	}
	review, err := execReviewLoop(ctx, a.cfg, a.reviewers)
	if err != nil {
		return failRuntime(streams, "review", err)
	}
	return finishReviewOutput(streams, a.format, review)
}

func finishReviewOutput(streams IO, format string, review subagents.Review) int {
	switch format {
	case "json":
		if code := writeJSONExit(streams, review); code != ExitOK {
			return code
		}
	case "stream":
		writeReviewStreamFinal(streams.Out, review)
	case "tree":
		renderReviewTree(streams.Out, review)
	default:
		formatReviewText(streams.Out, review)
	}
	if n := len(review.Rounds); n == 0 || review.Rounds[n-1].Verdict != status.ReviewShip {
		return ExitRuntime
	}
	return ExitOK
}

func newReviewStreamEmitter(w io.Writer) func(loop.ReviewEvent) {
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	return func(ev loop.ReviewEvent) {
		mu.Lock()
		_ = enc.Encode(ev)
		mu.Unlock()
	}
}

func writeReviewStreamFinal(w io.Writer, review subagents.Review) {
	verdict := status.ReviewUnjudged
	count := 0
	if n := len(review.Rounds); n > 0 {
		verdict = review.Rounds[n-1].Verdict
		count = len(review.Rounds[n-1].Findings)
	}
	_ = json.NewEncoder(w).Encode(struct {
		Kind     string               `json:"kind"`
		Verdict  status.ReviewVerdict `json:"verdict"`
		Findings int                  `json:"findings"`
		Review   subagents.Review     `json:"review"`
		At       time.Time            `json:"at"`
	}{Kind: "review_complete", Verdict: verdict, Findings: count, Review: review, At: time.Now().UTC()})
}

// reviewPreflight carries pre-resolved diff and static findings from review.scope into review.run.
type reviewPreflight struct {
	repo           string
	base           string
	head           string
	headSHA        string
	patchID        string
	files          []string
	staticFindings []subagents.Finding
}

func execReviewLoop(ctx context.Context, cfg loop.Config, wantReviewers int) (subagents.Review, error) {
	return execReviewLoopWith(ctx, cfg, wantReviewers, nil, nil)
}

func execReviewLoopWith(
	ctx context.Context, cfg loop.Config, wantReviewers int, gb GraphBackend, pre *reviewPreflight,
) (subagents.Review, error) {
	repo, err := planRepoRoot(cfg.Repo)
	if err != nil {
		return subagents.Review{}, err
	}
	if gb == nil {
		gb = defaultGraphBackend()
	}
	var files []string
	if pre != nil && pre.repo == repo && pre.base == cfg.Base && pre.head == cfg.Head {
		files = pre.files
		cfg.StaticFindings = pre.staticFindings
		if cfg.AuthorFamily == "" {
			cfg.AuthorFamily = firstNonEmpty(os.Getenv("HARNESS_AUTHOR_FAMILY"), "claude")
		}
	} else {
		cfg, files, err = resolveReviewDefaults(ctx, repo, cfg)
		if err != nil {
			return subagents.Review{}, err
		}
		cfg.StaticFindings = collectStaticReviewFindings(ctx, repo, files, gb, cfg.OnEvent)
	}
	cfg.Repo, cfg.StateDir, cfg.Querier = repo, paths.StateDir(), gb
	if cfg.NoLLM {
		return loop.Run(ctx, cfg)
	}
	reg, closeReg, err := newDriverRegistry()
	if err != nil {
		return subagents.Review{}, err
	}
	defer closeReg()
	want := resolveReviewerCount(wantReviewers, cfg.Families, files)
	disp, reachable, err := newReviewDispatcher(ctx, reg, cfg.AuthorFamily, cfg.Families, want)
	if err != nil {
		return subagents.Review{}, err
	}
	cfg.Families, cfg.Exec = reachable, disp
	return loop.Run(ctx, cfg)
}

func resolveReviewDefaults(ctx context.Context, repo string, cfg loop.Config) (loop.Config, []string, error) {
	if cfg.Head == "" {
		cfg.Head = "HEAD"
	}
	if cfg.AuthorFamily == "" {
		cfg.AuthorFamily = firstNonEmpty(os.Getenv("HARNESS_AUTHOR_FAMILY"), "claude")
	}
	if cfg.Base == "" {
		base, err := inferReviewBase(ctx, repo, cfg.Head)
		if err != nil {
			return cfg, nil, err
		}
		cfg.Base = base
	}
	diffs, err := diff.Collect(ctx, repo, cfg.Base, cfg.Head)
	if err != nil {
		return cfg, nil, err
	}
	files := make([]string, 0, len(diffs))
	for _, d := range diffs {
		if p := firstNonEmpty(d.NewPath, d.OldPath); p != "" {
			files = append(files, p)
		}
	}
	return cfg, files, nil
}

func inferReviewBase(ctx context.Context, repo, head string) (string, error) {
	headSHA, err := gitx.RevParse(ctx, repo, head+"^{commit}")
	if err != nil {
		return "", err
	}
	if mb, err := gitx.MergeBase(ctx, repo, "main", head); err == nil && mb != "" && mb != headSHA {
		return mb, nil
	}
	return head + "~1", nil
}

var securityPathMarkers = []string{
	"auth/", "vault/", "redact/", "proxy/", "ssh/", "remote/", "secret", "token", "crypto",
}

func resolveReviewerCount(requested int, explicitFamilies, files []string) int {
	if len(explicitFamilies) > 0 {
		return len(explicitFamilies)
	}
	if requested > 0 {
		return requested
	}
	for _, f := range files {
		lower := strings.ToLower(filepath.ToSlash(f))
		for _, marker := range securityPathMarkers {
			if strings.Contains(lower, marker) {
				return 2
			}
		}
	}
	return 1
}

// collectStaticReviewFindings runs quality caps, Markdown lint, and layer checks concurrently on changed files.
func collectStaticReviewFindings(
	ctx context.Context, repo string, files []string, gb GraphBackend, emit func(loop.ReviewEvent),
) []subagents.Finding {
	started := time.Now()
	var (
		wg       sync.WaitGroup
		simpOut  []subagents.Finding
		layerOut []subagents.Finding
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		raw, err := simplifyFindings(ctx, repo, files)
		if err != nil {
			simpOut = append(simpOut, subagents.Finding{
				Severity: status.SeverityMedium, File: repo, Line: 1,
				Claim: fmt.Sprintf("[static:simplify] check failed: %v", err),
			})
			return
		}
		for _, f := range raw {
			simpOut = append(simpOut, subagents.Finding{
				Severity: normalizeStaticSeverity(f.Severity),
				File:     f.File, Line: max(f.Line, 1),
				Claim: fmt.Sprintf("[%s] %s", f.Rule, f.Message),
			})
		}
	}()
	go func() {
		defer wg.Done()
		layerOut = collectLayerViolations(ctx, repo, files, gb)
	}()
	wg.Wait()
	out := append(simpOut, layerOut...)
	if emit != nil {
		emit(loop.ReviewEvent{
			Kind: "static_done", Stage: "static", Findings: len(out),
			ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond), At: time.Now().UTC(),
		})
	}
	return out
}

func collectLayerViolations(ctx context.Context, repo string, files []string, gb GraphBackend) []subagents.Finding {
	if gb == nil || len(files) == 0 {
		return nil
	}
	res, err := gb.Query(ctx, graph.Query{Op: graph.OpCheck, Root: repo}.Normalized())
	if err != nil {
		return []subagents.Finding{{
			Severity: status.SeverityMedium, File: repo, Line: 1,
			Claim: fmt.Sprintf("[static:layers] check failed: %v", err),
		}}
	}
	if res.Check == nil {
		return nil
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
			Severity: status.SeverityHigh, File: firstNonEmpty(rel, string(v.From)), Line: max(v.Line, 1),
			Claim: fmt.Sprintf("[layer:%s] %s (%s) -> %s (%s)", v.Kind, v.From, v.FromLayer, v.To, v.ToLayer),
		})
	}
	return out
}

func normalizeStaticSeverity(sev status.Severity) status.Severity {
	if sev.IsValid() {
		return sev
	}
	return status.SeverityMedium
}

type hoistedReviewPlan struct {
	plan    route.RoutePlan
	catalog *models.Catalog
}

// reviewDispatcher reuses pre-resolved plans across all concurrent shard calls and applies strict JSON Schema.
type reviewDispatcher struct {
	reg   *drivers.Registry
	plans map[string]hoistedReviewPlan
}

func newReviewDispatcher(
	ctx context.Context, reg *drivers.Registry, author string, explicit []string, want int,
) (reviewDispatcher, []string, error) {
	candidates := explicit
	if len(candidates) == 0 {
		candidates = []string{"gpt", "gemini", "claude"}
	}
	plans := map[string]hoistedReviewPlan{}
	var reachable, failures []string
	normAuthor := loop.NormalizeFamily(author)
	for _, fam := range candidates {
		norm := loop.NormalizeFamily(fam)
		if norm == "" || norm == normAuthor {
			continue
		}
		agent, ok := reviewFamilyAgents[norm]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: unknown family", norm))
			continue
		}
		in, err := loadPickInput(ctx, string(agent), resolveFlags{task: "code review"})
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", norm, err))
			continue
		}
		plan, err := pick.Plan(in)
		if err != nil || len(plan.Hops) == 0 {
			failures = append(failures, fmt.Sprintf("%s: no reachable route", norm))
			continue
		}
		plans[norm] = hoistedReviewPlan{plan: plan, catalog: in.Catalog}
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

func (d reviewDispatcher) RunReview(ctx context.Context, p loop.ReviewPrompt) (loop.ReviewOutput, error) {
	hoisted, ok := d.plans[p.Family]
	if !ok {
		return loop.ReviewOutput{}, fmt.Errorf("no hoisted plan for reviewer family %q", p.Family)
	}
	prompt := p.Instructions + "\n\n" + p.Context
	ctx, cancel := context.WithTimeout(ctx, reviewerTime(hoisted.plan))
	defer cancel()
	res, err := runDispatch(ctx, d.reg, dispatchRun{
		plan: hoisted.plan, workdir: p.Repo, prompt: prompt, outputSchema: loop.ReviewOutputSchema(),
	})
	if err != nil {
		return loop.ReviewOutput{}, err
	}
	out := loop.ReviewOutput{
		Text: res.Completion.Answer, Route: res.Completion.Route, Dispatch: res.Record.ID,
		Partial: res.Completion.Status != status.DispatchOK,
	}
	if hoisted.catalog != nil {
		if meta, ok := hoisted.catalog.Lookup(out.Route.Model); ok {
			out.Family = meta.Family
		}
	}
	if out.Partial && res.Completion.Error != "" {
		return out, fmt.Errorf("review dispatch %s: %s", res.Record.ID, res.Completion.Error)
	}
	return out, nil
}

// Reviewer time by lead agent: opencode was cut at 3 min in 51 of 137 runs (D2), gemini in 5 of 9 large shards.
const (
	reviewerTimeDefault = 3 * time.Minute
	reviewerTimeSlow    = 5 * time.Minute
)

func reviewerTime(plan route.RoutePlan) time.Duration {
	if len(plan.Hops) == 0 {
		return reviewerTimeDefault
	}
	switch plan.Hops[0].Route.Agent {
	case route.AgentOpencode, route.AgentGemini:
		return reviewerTimeSlow
	}
	return reviewerTimeDefault
}

const reviewSettleLine = "claude-code review settle <patch-id> <finding-id> --resolution fix|contest|escalate|techdebt [--cite file:line] --reason <text> [--format text|json]"

func runReviewSettle(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("review settle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	res := fs.String("resolution", "", "resolution (fix|contest|escalate|techdebt)")
	cite := fs.String("cite", "", "repository-relative file:line citation (required for contest)")
	reason := fs.String("reason", "", "non-empty justification for this resolution")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(reviewSettleLine))
	if code != -1 {
		return code
	}
	if len(pos) != 2 || *res == "" || (*format != "text" && *format != "json") {
		paintUsage(streams.Err, usageLine(reviewSettleLine))
		return ExitUsage
	}
	settled, err := loop.SettleInLedger(paths.StateDir(), pos[0], pos[1], status.Resolution(*res), *cite, *reason)
	if err != nil {
		return failRuntime(streams, "review settle", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, settled)
	}
	fmt.Fprintf(streams.Out, "settled %s [%s] %s (%s)\n", settled.ID, settled.Severity, settled.Resolution, settled.Reason)
	return ExitOK
}
