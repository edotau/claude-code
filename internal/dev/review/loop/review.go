package loop

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/agent/wire"
	resolve "github.com/edotau/claude-code/internal/cli/gatewayresolve"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// reviewJobEnv names the parent job record a detached split review updates with progress and its outcome.
const reviewJobEnv = "CLAUDE_REVIEW_JOB"

// reviewDiffTimeout bounds the git calls that build a review diff (a hung textconv helper would block forever).
var reviewDiffTimeout = 2 * time.Minute

// ReviewOptions are `<agent> review`'s flags; Focus is the trailing words.
type ReviewOptions struct {
	Uncommitted, PR, Adversarial, Background   bool
	DryRun, NoShard                            bool // DryRun: list drift rounds; NoShard: keep diff whole (--phase final)
	Base, Commit, Rubric, Model, Focus, Format string
	Overlay                                    string
	Round, Context                             string                // --round new|<ledger id>; --context comma list
	Concept, Lens, Spec                        string                // --concept/--lens file review; --spec diff-vs-spec review
	Fallbacks                                  map[string][]Reviewer // by reviewerKey: a pipeline dispatch's ordered successors
	Quorum                                     int                   // completed reviewers that end a round early; 0 waits for all
}

// Review is `<agent> review`: review scope's diff in one run, or in parts; a detached split replays args.
func Review(name string, args []string, o ReviewOptions) int {
	if rc, done := reviewEarly(name, o); done {
		return rc
	}
	if o.round() {
		return roundReview(name, o)
	}
	parent, perr := reviewParent()
	if perr != nil { // the job record cannot be closed later, so do not run a review nobody will be told about
		return helptext.Fail("%s review: %v", name, perr)
	}
	started := time.Now()
	fail := func(err error) int {
		if parent != nil { // a detached split's child: every exit closes the job record
			return finishSplitReview(parent, err)
		}
		return helptext.Fail("%s review: %v", name, err)
	}
	_, diff, o, err := reviewInput(name, o)
	if err != nil {
		return fail(err)
	}
	parts := reviewPartsWithSpec(name, diff, o.Adversarial, o.Focus, o.Rubric, o.Spec, 0)
	if o.Background && o.Format == "json" && parent == nil {
		return spawnSplitReview(name, args, len(parts), o.Format)
	}
	if len(parts) > 1 {
		return runSplitReview(name, args, parts, o, parent)
	}
	return runSingleReview(name, diff, o, parent, started)
}

// reviewLane runs the cloud review when the overlay sets cloud; a run with no overlay does no work here.
func reviewLane(name string, o ReviewOptions) (rc int, done bool) {
	value := cmp.Or(o.Overlay, os.Getenv(route.OverlayVar))
	if value == "" {
		return 0, false
	}
	ov, err := reviewOverlay(o)
	if err == nil {
		err = ov.CheckCloudAgent(name)
	}
	switch {
	case err != nil:
		return helptext.Fail("%s review: %v", name, err), true
	case o.Overlay != "" && (!ov.Cloud || name != "claude"):
		return helptext.Fail("%s review: --overlay only selects the cloud review; use $%s for the local one",
			name, route.OverlayVar), true
	case !ov.Cloud || name != "claude":
		return 0, false
	}
	o.Model = ov.Model // an overlay model reaches the cloud refusal like the flag
	return ultrareview(ov, o), true
}

// reviewOverlay is the review's overlay through ApplyOverlay: the stored one, --overlay, then a typed --model.
func reviewOverlay(o ReviewOptions) (agentconfig.Overlay, error) {
	ctx := context.Background()
	_, typed, inherited, err := ask.LoadOverlays(ctx, o.Overlay, "")
	if err != nil {
		return agentconfig.Overlay{}, err
	}
	var keys []string
	if o.Model != "" {
		keys = append(keys, "model")
	}
	reg, _ := providers.LoadShared() // nil on a load error: a unit then matches no row
	ov, _, err := agentconfig.ApplyOverlay(reg, keys, agentconfig.Overlay{Model: o.Model}, typed, inherited)
	return ov, err
}

// ultrareview is `claude review` with cloud set: the CLI's own cloud review of the branch, a base or a PR.
func ultrareview(ov agentconfig.Overlay, o ReviewOptions) int {
	ctx := context.Background()
	if o.Adversarial || o.Background || o.Rubric != "" || o.Model != "" || o.Round != "" || o.Concept != "" || o.Spec != "" {
		return helptext.Fail("claude review: the cloud review takes no --adversarial, --background, --rubric, --model, --round, --concept or --spec")
	}
	u := claude.Ultrareview{Base: o.Base, Commit: o.Commit, Focus: o.Focus, Uncommitted: o.Uncommitted, PR: o.PR, JSON: o.Format == "json"}
	argv, err := u.Argv()
	if err == nil {
		err = agentconfig.CloudGate(ctx, ov, "claude", "claude ultrareview", "the diff")
	}
	if err != nil {
		return helptext.Fail("claude review: %v", err)
	}
	return claude.RunUltrareview(ctx, argv)
}

// reviewInput is the working directory, the scope's diff and o with copilot's review model resolved.
func reviewInput(name string, o ReviewOptions) (string, []byte, ReviewOptions, error) {
	scope, err := parseScope(o.Uncommitted, o.Base, o.Commit, o.PR)
	if err != nil {
		return "", nil, o, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil, o, err
	}
	if o.Spec != "" {
		if o.Spec, err = resolveSpecFile(cwd, o.Spec); err != nil {
			return cwd, nil, o, err
		}
	}
	diff, err := reviewDiff(cwd, scope)
	if err != nil {
		return cwd, nil, o, err
	}
	o, err = reviewModelOptions(name, o)
	return cwd, diff, o, err
}

// round reports a ledgered review flag (--round or --context) on the command line.
func (o ReviewOptions) round() bool { return o.Round != "" || o.Context != "" }

// roundReview is `review --round`: one ledgered round in the foreground.
func roundReview(name string, o ReviewOptions) int {
	switch {
	case o.Round == "":
		return helptext.FailUsage("%s review: --context goes with --round", name)
	case o.Background:
		return helptext.FailUsage("%s review: --round runs in the foreground; a detached child would write the ledger", name)
	}
	if o.Round != "new" && (o.Uncommitted || o.PR || o.Base != "" || o.Commit != "") {
		return helptext.FailUsage("%s review: --round %s resumes the ledger, whose scope is fixed; drop the scope flags", name, o.Round)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	o, err = reviewModelOptions(name, o)
	if err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	return runRoundReview(name, cwd, o)
}

func reviewModelOptions(name string, o ReviewOptions) (ReviewOptions, error) {
	if name != "copilot" {
		return o, nil
	}
	model, err := copilot.ReviewModel(context.Background(), o.Model, reviewAuthorModel())
	o.Model = model
	return o, err
}

// Reviewer is the hop a review runs on; SameFamily marks a review by the author's own model family (lower trust).
type Reviewer struct {
	Agent, Model string
	SameFamily   bool
}

// reviewerKey names r in ReviewOptions.Fallbacks: two hops of one agent differ by model.
func reviewerKey(r Reviewer) string { return r.Agent + "\x00" + r.Model }

// ReviewHops is agentName's preview ladder under fallback (route.FallbackAgents or FallbackNone) as reviewer hops.
func ReviewHops(ctx context.Context, agentName, fallback string) ([]Reviewer, error) {
	// a preview never pins, but the reviewer's ask pins the confined workspace: lead there so each hop's model is served
	profile, provider := router.ConfineLeadContext(ctx, agentName, router.ArmProfileContext(ctx), "")
	if profile == "" && provider == "" && databricksPool(ctx) {
		provider = router.RouteDatabricks // pool databricks: every hop leads on a Databricks row, never an own login
	}
	return reviewHopsOn(ctx, agentName, fallback, profile, provider)
}

// databricksPool reports the run's pool (the overlay's pool, else routing.pool) as databricks.
func databricksPool(ctx context.Context) bool {
	ov, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	return err == nil && cmp.Or(ov.Pool, agent.DefaultPool()) == agent.PoolDatabricks
}

func reviewHopsOn(ctx context.Context, agentName, fallback, profile, provider string) ([]Reviewer, error) {
	ch, _, err := agent.PreviewRoute(ctx, agent.RouteReq{Agent: agentName, Profile: profile, Provider: provider,
		Fallback: fallback, Preview: true})
	if err != nil {
		return nil, err
	}
	hops := make([]Reviewer, 0, len(ch.Dispatches))
	for _, d := range ch.Dispatches {
		hops = append(hops, Reviewer{Agent: d.AskedAgent(), Model: d.AskModel()}) // a bare own-plan id would run on the session's route
	}
	return hops, nil
}

// ownFirstHops is agentName's own hops; an own-plan first hop leads on the profile its plain ask runs on instead.
func ownFirstHops(ctx context.Context, agentName string, reg *providers.Registry, regErr error) ([]Reviewer, error) {
	hops, err := ReviewHops(ctx, agentName, route.FallbackNone)
	if err != nil || len(hops) == 0 || !agent.OwnPlanModel(agentName, hops[0].Model) || regErr != nil {
		return hops, err
	}
	r, _, err := resolve.FirstHop(ctx, reg, agent.QueryFor(agent.PeekContext(ctx), agent.ModelQuery{Agent: agentName}), "")
	if err != nil || r.Profile == "" {
		return hops, nil // nothing better than the own plan: keep it
	}
	return reviewHopsOn(ctx, agentName, route.FallbackNone, r.Profile, "")
}

// rosterHop is one roster agent's own first hop (no agent fallback); ok is false when it is unavailable.
type rosterHop struct {
	Name string
	Hop  Reviewer
	OK   bool
}

// rosterCands is each selectable roster agent's own resolved route (PreviewRoute first so active confinement wins).
func rosterCands(ctx context.Context) []rosterHop {
	reg, regErr := providers.Load()
	peek := agent.PeekContext(ctx)
	var cands []rosterHop
	for _, n := range agent.SelectableRosterNames() {
		c := rosterHop{Name: n}
		hops, err := ownFirstHops(ctx, n, reg, regErr)
		if err == nil && len(hops) > 0 {
			c.Hop, c.OK = hops[0], true
			cands = append(cands, c)
			continue
		}
		if regErr == nil {
			q := agent.QueryFor(peek, agent.ModelQuery{Agent: n})
			if r, err := agent.ResolveRun(reg, q, time.Now()); err == nil && r.Profile != "" && r.Model != "" && r.Served != agent.ServedNo {
				c.Hop, c.OK = Reviewer{Agent: n, Model: r.Model}, true
			}
		}
		cands = append(cands, c)
	}
	return cands
}

// rosterHops is the available roster hops other than pi and the author, each labelled with the asked agent's name.
func rosterHops(author string, cands []rosterHop) []Reviewer {
	var out []Reviewer
	for _, c := range cands {
		if c.OK && c.Name != agentid.Pi && c.Name != author {
			out = append(out, Reviewer{Agent: c.Name, Model: c.Hop.Model})
		}
	}
	return out
}

// pickReviewer is the first other-family hop of the ladder in order; router.Aliases runs from the top tier down.
func pickReviewer(authorModel string, hops []Reviewer) Reviewer {
	author := router.ReviewFamily("", authorModel)
	for _, h := range hops {
		if f := router.ReviewFamily(h.Agent, h.Model); f != "" && f != author {
			return h
		}
	}
	tier := slices.Index(router.Aliases, models.FamilyOf(authorModel))
	return Reviewer{Agent: agentid.Claude, Model: router.Aliases[max(tier-1, 0)], SameFamily: author == agentid.Claude}
}

func reviewAuthorModel() string {
	_, values := agent.RunValues(context.Background(), nil) // an env-wiped leaf still names its dispatch
	if id := values[proc.DispatchIDEnv]; id != "" {
		if record, err := agent.LoadRecord(id); err == nil && record.Model != "" {
			return record.Model
		}
	}
	return os.Getenv("CLAUDE_MODEL")
}

func runSingleReview(name string, diff []byte, o ReviewOptions, parent *agent.Record, started time.Time) int {
	askArgs, cleanup, err := reviewArgsWithSpec(name, diff, o.Adversarial, o.Background, o.Focus, o.Rubric, o.Model, o.Spec)
	if err != nil {
		if parent != nil {
			return finishSplitReview(parent, err)
		}
		return helptext.Fail("%s review: %v", name, err)
	}
	defer cleanup()
	if parent == nil {
		return runReviewAsk(name, askArgs, o)
	}
	ans, usage, rc := reviewPartAnswer(context.Background(), name, askArgs, o) // the parent record sums the one run's usage
	addReviewUsage(parent, usage)
	if _, err := io.WriteString(os.Stdout, ans); err != nil {
		return finishSplitReview(parent, fmt.Errorf("write review: %w", err))
	}
	if rc != 0 { // the diff no longer splits in the child: the one run's outcome is the job's
		return finishSplitReview(parent, fmt.Errorf("review failed: %s", lastDispatchError(name, started)))
	}
	return finishSplitReview(parent, nil)
}

// reviewParent loads the job record a detached split review's child reports to; nil in a foreground review.
func reviewParent() (*agent.Record, error) {
	id := os.Getenv(reviewJobEnv)
	if id == "" {
		return nil, nil
	}
	r, err := agent.LoadRecord(id)
	if err != nil {
		return nil, fmt.Errorf("job record %s unreadable: %w", id, err)
	}
	return &r, nil
}

// reviewDiff materializes scope's diff in cwd under reviewDiffTimeout.
func reviewDiff(cwd string, scope diffScope) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	return diff(ctx, cwd, scope)
}

// runSplitReview runs a multi-part review: detached as one job when background, else sequentially in place.
func runSplitReview(name string, args []string, parts []part, o ReviewOptions, parent *agent.Record) int {
	if o.Background && os.Getenv(reviewJobEnv) == "" {
		return spawnSplitReview(name, args, len(parts), o.Format)
	}
	answers := make([]string, 0, len(parts))
	for i, p := range parts {
		setReviewProgress(parent, fmt.Sprintf("part %d/%d", i+1, len(parts)))
		askArgs, cleanup, err := reviewArgsWithSpec(name, p.Diff, o.Adversarial, false,
			strings.TrimSpace(o.Focus+"\n"+p.Header(i+1, len(parts))), o.Rubric, o.Model, o.Spec)
		if err != nil {
			werr := printReviewMerged(o, parts, answers)
			return finishSplitReview(parent, errors.Join(fmt.Errorf("part %d/%d: %w", i+1, len(parts), err), werr))
		}
		partStart := time.Now()
		ans, usage, rc := reviewPartAnswer(context.Background(), name, askArgs, o)
		addReviewUsage(parent, usage)
		cleanup()
		if rc != 0 {
			werr := printReviewMerged(o, parts, answers)
			return finishSplitReview(parent, errors.Join(
				fmt.Errorf("part %d/%d failed: %s", i+1, len(parts), lastDispatchError(name, partStart)), werr))
		}
		answers = append(answers, ans)
	}
	if err := printReviewMerged(o, parts, answers); err != nil {
		return finishSplitReview(parent, fmt.Errorf("write merged report: %w", err))
	}
	return finishSplitReview(parent, nil)
}

// printMerged writes the merged report of the answers so far to stdout and returns any write failure.
func printMerged(adversarial bool, parts []part, answers []string) error {
	_, err := fmt.Fprint(os.Stdout, mergeReports(adversarial, parts, answers))
	return err
}

// spawnSplitReview detaches this same review (minus --background) as one job that runs the parts in order.
func spawnSplitReview(name string, args []string, n int, format string) int {
	return spawnJob(name+" review", name, fmt.Sprintf("%s review split into %d parts", name, n), fmt.Sprintf("part 0/%d", n),
		format, func(id string) ([]string, []string) {
			return append([]string{name, "review"}, slices.DeleteFunc(slices.Clone(args), isBackgroundFlag)...),
				[]string{reviewJobEnv + "=" + id}
		})
}

// spawnJob records a background job, spawns the child argv(id) returns and reports its id; who tags errors.
func spawnJob(who, agentName, prompt, progress, format string, argv func(id string) ([]string, []string)) int {
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("%s: %v", who, err)
	}
	ctx := context.Background()
	rec, err := ask.NewClient().Record(ctx, agent.RunOptions{Agent: agentName, Prompt: prompt, WorkDir: cwd, Background: true}, nil)
	if err != nil {
		return helptext.Fail("%s: %v", who, err)
	}
	rec.Progress = progress
	if err := rec.Save(); err != nil { // the child loads this record by id: without it the job would never be visible
		return helptext.Fail("%s: job record not saved: %v", who, err)
	}
	args, env := argv(rec.ID)
	if err := agent.SpawnArgvContext(ctx, &rec, args, env); err != nil {
		return helptext.Fail("%s: %v", who, ask.FailSpawn(&rec, err))
	}
	if err := rec.Save(); err != nil { // records the child's pid so status can tell running from lost
		fmt.Fprintf(os.Stderr, "%s: job pid not recorded: %v\n", who, err)
	}
	if err := ask.ReportBackgroundStart(format, rec); err != nil {
		return helptext.Fail("%s: job %s started; write job id: %v", who, rec.ID, err)
	}
	return 0
}

// isBackgroundFlag matches --background and -background, bare or with =value.
func isBackgroundFlag(a string) bool {
	name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
	return strings.HasPrefix(a, "-") && name == "background"
}

// finishSplitReview closes the parent job record (when any) with err's text and returns the exit code.
func finishSplitReview(parent *agent.Record, err error) int {
	if parent != nil {
		parent.Progress = ""
		result := wire.Result{}
		if parent.Usage != nil {
			result.Usage = *parent.Usage
		}
		parent.Finish(result, err, time.Since(parent.Time))
		if serr := parent.Save(); serr != nil {
			fmt.Fprintf(os.Stderr, "review: job record not saved: %v\n", serr)
		}
	}
	if err != nil {
		return helptext.Fail("review: %v", err)
	}
	return 0
}

// captureAnswer runs f with a private writer for its answer and returns what it wrote; stdout is untouched.
func captureAnswer(f func(out io.Writer) int) (string, int) {
	var b bytes.Buffer
	rc := f(&b)
	return b.String(), rc
}

func sumReviewUsage(a, b wire.Usage) wire.Usage {
	return wire.Usage{InputTokens: a.InputTokens + b.InputTokens, OutputTokens: a.OutputTokens + b.OutputTokens,
		CacheCreationTokens: a.CacheCreationTokens + b.CacheCreationTokens, CacheReadTokens: a.CacheReadTokens + b.CacheReadTokens,
		CostUSD: a.CostUSD + b.CostUSD}
}

func addReviewUsage(parent *agent.Record, usage wire.Usage) {
	if parent == nil {
		return
	}
	total := usage
	if parent.Usage != nil {
		total = sumReviewUsage(*parent.Usage, usage)
	}
	parent.Usage = &total
}

// modelAlias is the alias backing a model id (the id itself when it is an alias or has none).
func modelAlias(model string) string {
	if canonical, _, ok := models.Resolve(model); ok {
		return cmp.Or(models.AliasOf(canonical), model)
	}
	return model
}

const maxLoopReviewers = 5

// pickReviewers picks up to n distinct-family reviewers without topping up with the author's family.
func pickReviewers(authorModel string, hops []Reviewer, n int) []Reviewer {
	var out []Reviewer
	authorAlias := modelAlias(authorModel)
	pool := slices.Clone(hops)
	for len(out) < n {
		r := pickReviewer(authorModel, pool)
		if len(out) > 0 && r.SameFamily != out[0].SameFamily { // other families ran out: never top up with the author's own
			break
		}
		if slices.Contains(out, r) {
			i := slices.IndexFunc(router.Aliases, func(m string) bool {
				return m != authorAlias && !slices.Contains(out, Reviewer{Agent: r.Agent, Model: m, SameFamily: true})
			})
			if i < 0 {
				break
			}
			r.Model = router.Aliases[i]
		}
		out = append(out, r)
		fam := router.ReviewFamily(r.Agent, r.Model)
		pool = slices.DeleteFunc(slices.Clone(pool), func(h Reviewer) bool { return router.ReviewFamily(h.Agent, h.Model) == fam })
	}
	return out
}

// fillReviewerTiers tops up out toward want with alternate model tiers of already-picked other-family reviewers.
func fillReviewerTiers(out []Reviewer, want int) []Reviewer {
	if len(out) == 0 || len(out) >= want || out[0].SameFamily {
		return out
	}
	base := slices.Clone(out)
	for _, alias := range router.Aliases {
		for _, r := range base {
			if len(out) >= want {
				return out
			}
			cand := Reviewer{Agent: r.Agent, Model: alias}
			if modelAlias(r.Model) == alias || slices.Contains(out, cand) {
				continue
			}
			out = append(out, cand)
		}
	}
	return out
}

// reviewerDiffFiles is diffFiles; a test swaps it to classify file sets without a git repo per case.
var reviewerDiffFiles = diffFiles

// reviewerCount is --reviewers when typed (clamped to 1..5), else 2, or 3 for 4+ Go packages or safety/settings diffs.
func reviewerCount(ctx context.Context, d *reviewLoop) int {
	if d.o.Reviewers > 0 {
		if d.o.Reviewers > maxLoopReviewers {
			fmt.Fprintf(os.Stderr, "review loop: clamping --reviewers %d to %d\n", d.o.Reviewers, maxLoopReviewers)
			return maxLoopReviewers
		}
		return d.o.Reviewers
	}
	base, err := d.baseRef(ctx)
	if err != nil {
		return 2
	}
	files, err := reviewerDiffFiles(ctx, d.cwd, base)
	if err != nil {
		return 2
	}
	pkgs := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, ".go") {
			pkgs[filepath.Dir(f)] = true
		}
		if strings.HasPrefix(f, "internal/hooks/safety") || strings.HasPrefix(f, "internal/platform/settings") {
			return 3
		}
	}
	if len(pkgs) >= 4 {
		return 3
	}
	return 2
}

// reviewerList is every reviewer of a round; a loop built with only reviewer set has that one.
func reviewerList(d *reviewLoop) []Reviewer {
	if len(d.reviewers) == 0 {
		return []Reviewer{d.reviewer}
	}
	return d.reviewers
}

// fixerModel is the model the fixer's first hop runs, the author of every later change; else this run's author.
func fixerModel(ctx context.Context, fixer string) string {
	ch, _, err := agent.PreviewRoute(ctx, agent.RouteReq{Agent: fixer, Preview: true})
	if err == nil && len(ch.Dispatches) > 0 && ch.Dispatches[0].Model != "" {
		return ch.Dispatches[0].Model
	}
	return reviewAuthorModel()
}

func reviewerLabels(rs []Reviewer) string {
	labels := make([]string, len(rs))
	for i, r := range rs {
		labels[i] = reviewerLabel(r)
	}
	return strings.Join(labels, "; ")
}

func reviewerLabel(r Reviewer) string {
	s := r.Agent + " (" + cmp.Or(r.Model, "its default model") + ")"
	if r.SameFamily {
		s += ", same family as the author: lower trust"
	}
	return s
}
