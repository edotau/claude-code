package ask

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/review/bench"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// DefaultReviewLoopRounds is `review loop --rounds` unset and its cap; the loop stops at the first clean round.
const DefaultReviewLoopRounds = 3

const (
	loopModeReview     = "review"
	loopModeBench      = "bench"
	stopRounds         = "rounds"
	stopFixerFailed    = "fixer-failed"
	stopSimplifyFailed = "simplify-failed"
	stopFinal          = "final"
	stopHandover       = "handover"
	phaseOther         = "other"
	phaseSelf          = "self"
	phaseFinal         = "final"
)

// ReviewLoopOptions are `review loop`'s flags; Args is the command line a --background child replays.
type ReviewLoopOptions struct {
	Mode, Agent, Fixer        string
	Phase                     string // other (default), self (fixer's family, capped like the rest) or final (one other-family round)
	Rounds                    int
	Uncommitted               bool
	Base, Commit, Format, Pkg string
	Concept, Lens             string // --concept file reviewed through --lens ids|all
	Paths, Args               []string
	DryRun, Background        bool
	Fix                       fixBar // --fix: the least severe level still fixed; zero is the default bar
	Simplify                  bool   // the simplify stage, run to completion before round 1's review
	Job                       string // internal: the job record a detached loop closes
	Reserved                  string // internal, bench: the commit sha whose loop slot the post-commit worker reserved
}

// fixOutcome is the fixer's typed answer for one finding; its schema is generated from it.
type fixOutcome struct {
	ID     string `json:"id"`
	Action string `json:"action" jsonschema:"enum=fix|contest|escalate"`
	Cite   string `json:"cite,omitempty"`
	Plan   string `json:"plan,omitempty" jsonschema:"description=one line: the intended change, only for action fix"`
}

type fixRows struct {
	Outcomes []fixOutcome `json:"outcomes"`
}

var fixOutcomesSchema = wire.SchemaFor[fixRows]()

// fixLineRE is the line fallback without native structured output: "<id> fix|contest <cite>|escalate".
var fixLineRE = regexp.MustCompile(`^\s*([A-Za-z0-9._/-]+)\s+(fix|contest|escalate)(?:\s+(.+?))?\s*$`)

// loopRoundStat is one round's cost; review tokens are summed from the reviewer's dispatch records in the round.
type loopRoundStat struct {
	N            int   `json:"n"`
	ReviewTokens int   `json:"review_tokens"`
	FixTokens    int   `json:"fix_tokens"`
	Ms           int64 `json:"duration_ms"`
}

// reviewLoopOut is `review loop --format json`; a concept loop names its file and next command instead of a test.
type reviewLoopOut struct {
	Ledger   string          `json:"ledger"`
	Rounds   []loopRoundStat `json:"rounds"`
	Simplify *simplifyOut    `json:"simplify,omitempty"`
	SimpFail bool            `json:"simplify_failed,omitempty"`
	Stop     string          `json:"stop"`
	Open     []roundFinding  `json:"open"`
	Test     string          `json:"test"`
	Concept  string          `json:"concept,omitempty"`
	Next     string          `json:"next,omitempty"`
}

type reviewLoop struct {
	o          ReviewLoopOptions
	root, cwd  string
	reviewer   Reviewer   // the first reviewer; the concept loop's only one
	reviewers  []Reviewer // every reviewer of a round, run at once; empty means just reviewer
	base       string     // the commit the diff starts from, read once
	fixer      string
	st         reviewFile
	stats      []loopRoundStat
	job        *agent.Record // a detached loop's job record: progress and summed usage; nil in the foreground
	lens       lensInput     // a concept loop's checked concept and lenses
	conceptDir string        // the root conceptRel is under: the repo, or the file's own directory outside it
	conceptRel string        // the concept file, the fixer's only writable target; "" in a diff loop
	simp       *simplifyOut
	simpFailed bool
}

// ReviewLoop is `review loop`: review, fix and re-review rounds on one ledger, or the bench fix loop.
func ReviewLoop(o ReviewLoopOptions) int {
	if err := o.check(); err != nil {
		return helptext.FailUsage("review loop: %v", err)
	}
	if o.Background && o.Job == "" && !o.DryRun {
		return spawnReviewLoop(o)
	}
	var job *agent.Record
	if o.Job != "" {
		r, err := agent.LoadRecord(o.Job)
		if err != nil {
			return helptext.Fail("review loop: job record %s unreadable: %v", o.Job, err)
		}
		job = &r
	}
	if o.Mode == loopModeBench {
		rc := runBenchLoop(o)
		closeLoopJob(job, loopExitErr(rc, "bench loop exit %d", rc))
		return rc
	}
	return runReviewLoop(o, job)
}

// loopExitErr is nil on exit 0, else the formatted error that fails a detached loop's job record.
func loopExitErr(rc int, format string, a ...any) error {
	if rc == 0 {
		return nil
	}
	return fmt.Errorf(format, a...)
}

// check refuses a mode, round count or flag mix the loop cannot run.
func (o ReviewLoopOptions) check() error {
	if err := cmp.Or(o.checkPhase(), o.checkConcept()); err != nil {
		return err
	}
	switch {
	case o.Rounds < 1:
		return errors.New("--rounds needs at least 1")
	case o.Mode == loopModeBench:
		return o.checkBench()
	case o.Rounds > DefaultReviewLoopRounds:
		return fmt.Errorf("--rounds is at most %d in review mode: a diff still not clean after %d rounds needs a redesign, "+
			"not another round", DefaultReviewLoopRounds, DefaultReviewLoopRounds)
	case o.Mode != loopModeReview:
		return fmt.Errorf("--mode %q: want review or bench", o.Mode)
	case o.Pkg != "" || len(o.Paths) > 0 || o.Reserved != "":
		return errors.New("--path, --pkg and --reserved go with --mode bench")
	}
	_, err := parseScope(o.Uncommitted, o.Base, o.Commit, false)
	return err
}

// checkConcept refuses --lens without --concept, and a concept loop with a diff scope or bench mode.
func (o ReviewLoopOptions) checkConcept() error {
	switch {
	case o.Concept != "" && strings.Contains(o.Agent, ","):
		return errors.New("--concept reviews through one agent: drop the comma list from --agent")
	case o.Concept == "" && o.Lens != "":
		return errors.New("--lens goes with --concept")
	case o.Concept == "":
		return nil
	case o.Mode == loopModeBench:
		return errors.New("--concept runs in --mode review; drop --mode bench")
	case o.Uncommitted || o.Base != "" || o.Commit != "":
		return errors.New("--concept reviews a file, not a diff: drop --uncommitted, --base and --commit")
	}
	return nil
}

func (o ReviewLoopOptions) checkBench() error {
	if o.Agent != "" || o.Fixer != "" || o.Uncommitted || o.Base != "" || o.Commit != "" {
		return errors.New("--mode bench takes --rounds, --path and --pkg only; the bench loop picks its own leaves")
	}
	if o.Format == helptext.JSON {
		return errors.New("--mode bench prints the bench loop's text report; drop --format json")
	}
	return nil
}

// benchArgs is the `review bench` argv for o, carrying a slot the post-commit worker already reserved.
func benchArgs(o ReviewLoopOptions) []string {
	args := []string{"--loop", "--max", strconv.Itoa(o.Rounds)}
	if o.Pkg != "" {
		args = append(args, "--pkg", o.Pkg)
	}
	for _, p := range o.Paths {
		args = append(args, "--path", p)
	}
	if o.Reserved != "" {
		args = append(args, "--reserved", o.Reserved)
	}
	return args
}

// runBenchLoop runs the existing benchmark fix loop: its lane, measurement, KEEP/REVERT and scorecard are its own.
func runBenchLoop(o ReviewLoopOptions) int {
	args := benchArgs(o)
	if o.DryRun {
		fmt.Printf("review loop dry-run: mode bench, %d candidate(s)\nruns: claude-code review bench %s\n",
			o.Rounds, strings.Join(args, " "))
		fmt.Println("each candidate: own lane, before/after A/B run, Opus judge (fallback none), KEEP or REVERT")
		return 0
	}
	return bench.RunBench(args, os.Stdout, os.Stderr)
}

func runReviewLoop(o ReviewLoopOptions, job *agent.Record) int {
	ctx := context.Background()
	if o.Phase == phaseFinal && o.Base != "" && !o.DryRun {
		if err := syncBaseIntoLane(ctx, o.Base); err != nil {
			closeLoopJob(job, err)
			return helptext.Fail("review loop: %v", err)
		}
	}
	d, rc := newReviewLoop(ctx, o, job)
	if d == nil {
		return rc
	}
	if o.DryRun {
		closeLoopJob(job, nil)
		return d.dryRun()
	}
	stop, err := d.run(ctx)
	if err != nil {
		closeLoopJob(job, err)
		return helptext.Fail("review loop: %v", err)
	}
	stop = recheckSimplify(ctx, d, stop)
	if d.simpFailed {
		loopLogf("simplify failed; its edits to the tree, if any, stay")
		if stop == "clean" {
			stop = stopSimplifyFailed
		}
	}
	rc = d.finish(ctx, stop)
	closeLoopJob(job, loopExitErr(rc, "review loop stopped: %s, %d open", stop, len(d.lastOpen())))
	return rc
}

// syncBaseIntoLane merges base into the lane so the final round reviews what lands; a conflict aborts and names files.
func syncBaseIntoLane(ctx context.Context, base string) error {
	out, err := exec.CommandContext(ctx, "git", "merge", "--no-edit", base).CombinedOutput()
	if err == nil {
		return nil
	}
	files, _ := exec.CommandContext(ctx, "git", "diff", "--name-only", "--diff-filter=U").Output()
	if abort, aerr := exec.CommandContext(ctx, "git", "merge", "--abort").CombinedOutput(); aerr != nil && len(files) > 0 {
		return fmt.Errorf("merge of %s conflicted and git merge --abort failed, abort by hand: %v (%s)", base, aerr, bytes.TrimSpace(abort))
	}
	if len(files) > 0 {
		return fmt.Errorf("syncing %s into the lane conflicted in %s; lane unchanged, resolve it in the lane "+
			"(worktree land --resolve-agent <agent>) and re-run", base, strings.Join(strings.Fields(string(files)), ", "))
	}
	return fmt.Errorf("syncing %s into the lane: %v (%s)", base, err, bytes.TrimSpace(out))
}

// recheckSimplify reruns the gate if simplify failed or wrote after fix rounds; a new break is the fixer's.
func recheckSimplify(ctx context.Context, d *reviewLoop, stop string) string {
	if d.simp == nil || (d.simp.gateErr == nil && (d.simp.Files == 0 || len(d.stats) <= 1)) {
		return stop
	}
	s := simplifyStage{root: d.root, cwd: d.cwd, base: d.base, fixer: d.fixer}
	own := d.simp.gateErr != nil
	if d.simp.gateErr = s.gate(ctx); d.simp.gateErr == nil {
		return stop
	}
	loopLogf("simplify: gate still failing: %v", d.simp.gateErr)
	switch {
	case own || len(d.stats) <= 1:
		d.simpFailed = true
	case stop == "clean":
		return stopFixerFailed
	}
	return stop
}

// newReviewLoop resolves the repo, a concept loop's readiness gate and the reviewer; nil and the exit code on failure.
func newReviewLoop(ctx context.Context, o ReviewLoopOptions, job *agent.Record) (*reviewLoop, int) {
	fail := func(usage bool, err error) (*reviewLoop, int) {
		closeLoopJob(job, err)
		if usage {
			return nil, helptext.FailUsage("review loop: %v", err)
		}
		return nil, helptext.Fail("review loop: %v", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(false, err)
	}
	root := paths.GitTop(ctx, cwd)
	if root == "" {
		return fail(true, errors.New("needs a git repository"))
	}
	d := &reviewLoop{o: o, root: root, cwd: cwd, fixer: cmp.Or(o.Fixer, agentid.Claude), job: job}
	if o.Concept != "" { // the readiness gate runs before any model call, dry runs included
		if d.lens, err = prepareLens(ctx, ReviewOptions{Concept: o.Concept, Lens: cmp.Or(o.Lens, "all")}); err != nil {
			return fail(true, err)
		}
		d.conceptDir, d.conceptRel = conceptPlace(root, d.lens.concept)
	}
	if err := d.pickReviewers(ctx); err != nil {
		return fail(false, fmt.Errorf("reviewer: %w", err))
	}
	return d, 0
}

// conceptPlace is (root, repo-relative path) for a concept inside the repo, else (its directory, its base name).
func conceptPlace(root, concept string) (dir, rel string) {
	if r, err := filepath.Rel(paths.Canon(root), paths.Canon(concept)); err == nil && filepath.IsLocal(r) {
		return root, filepath.ToSlash(r)
	}
	return filepath.Dir(concept), filepath.Base(concept)
}

// pickReviewers is --agent's comma list, else the pi runner for a concept loop, else other families than the fixer's.
func (d *reviewLoop) pickReviewers(ctx context.Context) error {
	if d.o.Agent != "" || d.o.Concept != "" {
		for name := range strings.SplitSeq(cmp.Or(d.o.Agent, agentid.Pi), ",") {
			if name = strings.TrimSpace(name); name != "" {
				d.reviewers = append(d.reviewers, Reviewer{Agent: name})
			}
		}
		if len(d.reviewers) == 0 {
			return errors.New("--agent names no reviewer")
		}
		d.reviewer = d.reviewers[0]
		return nil
	}
	author := fixerModel(ctx, d.fixer)
	if d.o.Phase == phaseSelf { // the fixer's own family reviews: one reviewer, flagged as lower trust
		d.reviewer = Reviewer{Agent: d.fixer, Model: author, SameFamily: true}
		d.reviewers = []Reviewer{d.reviewer}
		return nil
	}
	hops, err := ReviewHops(ctx, d.fixer, route.FallbackAgents)
	if err != nil {
		return err
	}
	hops = append(hops, rosterHops(d.fixer, rosterCands(ctx))...) // other families after the author's own ladder
	d.reviewers = pickReviewers(author, hops, reviewerCount(ctx, d))
	d.reviewer = d.reviewers[0]
	return nil
}

// pickReviewers is up to n reviewers, each from a different model family, by pickReviewer's order and fallback.
func pickReviewers(authorModel string, hops []Reviewer, n int) []Reviewer {
	var out []Reviewer
	authorAlias := modelAlias(authorModel)
	for len(out) < n {
		r := pickReviewer(authorModel, hops)
		if slices.Contains(out, r) { // only the same-family fallback repeats: take another tier of it for a second sample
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
		hops = slices.DeleteFunc(slices.Clone(hops), func(h Reviewer) bool { return router.ReviewFamily(h.Agent, h.Model) == fam })
	}
	return out
}

// reviewerCount is 2 reviewers, 3 when the diff spans 4+ Go packages or touches the safety hooks or settings.
func reviewerCount(ctx context.Context, d *reviewLoop) int {
	base, err := d.baseRef(ctx)
	if err != nil {
		return 2
	}
	files, err := diffFiles(ctx, d.cwd, base)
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

// baseRef is the commit the loop's diff scope starts from (the ledger's base before it exists); errors when unreadable.
func (d *reviewLoop) baseRef(ctx context.Context) (string, error) {
	if d.base == "" {
		d.base = cmp.Or(d.st.Base, d.st.Head)
	}
	if d.base == "" {
		head, _ := proc.RunGit(ctx, d.root, "rev-parse", "HEAD")
		scope, err := parseScope(d.o.Uncommitted, d.o.Base, d.o.Commit, false)
		if err != nil {
			return "", err
		}
		if d.base, err = scopeBase(ctx, d.cwd, scope, strings.TrimSpace(head)); err != nil {
			d.base = ""
			return "", err
		}
	}
	if d.base == "" {
		return "", errors.New("the diff base is empty")
	}
	return d.base, nil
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

func (d *reviewLoop) dryRun() int {
	how, what := "lines", "mode review"
	if nativeSchema(d.fixer) {
		how = "--output-schema"
	}
	if d.o.Concept != "" {
		what = "concept loop"
	}
	rs := reviewerList(d)
	simp := ""
	if d.o.Simplify && d.o.Concept == "" && d.o.Phase != phaseFinal && d.o.Phase != phaseSelf {
		simp = " + simplify before round 1's review"
	}
	fmt.Printf("review loop dry-run: %s\nrounds: %s\nreviewer count: %d%s\nfix: %s\nreviewers: %s\n",
		what, roundsLine(d.o), len(rs), simp, d.o.Fix, reviewerLabels(rs))
	if d.o.Phase == phaseFinal {
		fmt.Println("fix pass: none; a non-clean final round returns to self")
	} else {
		fmt.Printf("fixer: %s\nstep 1: read-only triage, outcomes by %s\n"+
			"step 2: edit only findings marked fix\n", d.fixer, how)
	}
	fmt.Printf("%s\nledger: %s\n", d.dryScope(), filepath.Join(reviewDir(), "<new id>.json"))
	return 0
}

// dryScope is the dry run's scope lines: the concept, its lenses and write gate, or the diff and the simplify stage.
func (d *reviewLoop) dryScope() string {
	if d.o.Concept != "" {
		ids := make([]string, len(d.lens.lenses))
		for i, l := range d.lens.lenses {
			ids[i] = l.ID
		}
		return fmt.Sprintf("concept: %s (the fixer's only writable file)\nlenses: %s",
			d.lens.concept, strings.Join(ids, ", "))
	}
	scope, _ := parseScope(d.o.Uncommitted, d.o.Base, d.o.Commit, false) // check already passed
	out := "scope: " + strings.TrimSpace(scope.Kind+" "+scope.Ref)
	if d.o.Phase == phaseFinal && d.o.Base != "" {
		out += "\nbefore review: merge --base " + d.o.Base + " into the lane"
	}
	if d.o.Phase == phaseFinal || d.o.Phase == phaseSelf {
		out += "\nsimplify: skipped in self and final phases"
	} else if !d.o.Simplify {
		out += "\nsimplify: skipped (--simplify=false)"
	}
	return out
}

func nativeSchema(name string) bool {
	return agent.SchemaFor(name).Eng().Caps().OutputSchema == agent.Native
}

func loopLogf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "review loop: "+format+"\n", a...)
}

// run drives rounds: review, stop check, then a fix pass for every round short of the bar, until one is clean.
func (d *reviewLoop) run(ctx context.Context) (string, error) {
	for n := 1; n <= d.o.Rounds; n++ {
		step := d.round
		if d.o.Phase == phaseFinal {
			step = d.finalRound
		}
		stop, done, err := step(ctx, n)
		if err != nil || done {
			return stop, err
		}
	}
	return stopRounds, nil
}

// round runs review n, with the simplify stage before it in round 1; a round short of the bar gets a fix pass.
func (d *reviewLoop) round(ctx context.Context, n int) (string, bool, error) {
	setReviewProgress(d.job, fmt.Sprintf("round %d/%d", n, d.o.Rounds))
	start := time.Now()
	stat := loopRoundStat{N: n}
	if simplifiesIn(d.o, n) {
		if err := d.simplifyFirst(ctx); err != nil {
			return "", false, err
		}
	}
	if err := d.review(ctx, &stat); err != nil {
		return "", false, err
	}
	stop, done := d.st.stop()
	if !done || stop == "clean" && d.owesFixes() {
		if capped(d.o, n) {
			stop, done = stopRounds, true
			if d.o.Phase == phaseSelf {
				stop = stopHandover
			}
		} else {
			stop, done = d.fix(ctx, &stat) // re-read every open finding: fix it or contest it with a cite
		}
	}
	stat.Ms = time.Since(start).Milliseconds()
	d.stats = append(d.stats, stat)
	return stop, done, nil
}

// simplifyFirst validates every reviewer before the writable simplify leaf runs, then runs the stage.
func (d *reviewLoop) simplifyFirst(ctx context.Context) error {
	for _, r := range reviewerList(d) {
		if _, err := reviewModelOptions(r.Agent, ReviewOptions{Model: r.Model}); err != nil {
			return err
		}
	}
	d.simplify(ctx)
	return nil
}

// simplify runs the simplify stage to completion; its outcome lands in d.simp. An unreadable or empty base skips it.
func (d *reviewLoop) simplify(ctx context.Context) {
	if d.o.Commit != "" && !commitIsHead(ctx, d.root, d.o.Commit) { // base X^ would let the leaf edit every file changed since X
		loopLogf("simplify skipped: --commit %s is not HEAD", d.o.Commit)
		return
	}
	base, err := d.baseRef(ctx)
	if err != nil {
		loopLogf("simplify skipped: %v", err)
		return
	}
	setReviewProgress(d.job, "round 1: simplify")
	s := simplifyStage{root: d.root, cwd: d.cwd, base: base, fixer: d.fixer}
	before := patchOf(d.root, base)
	start := time.Now()
	out, err := s.run(ctx)
	if out != nil {
		out.Ms = time.Since(start).Milliseconds()
		addReviewUsage(d.job, out.usage)
	}
	d.simp = out
	if err != nil {
		loopLogf("simplify: %v", err)
		d.simpFailed = true
	}
	if out != nil && out.gateErr != nil {
		loopLogf("simplify: %v; rechecked on the final tree", out.gateErr)
	}
	files := 0
	if out != nil {
		files = out.Files
	}
	if simplifyWrote(before, patchOf(d.root, base), files) {
		loopLogf("simplify changed the tree; round 1 reviews the simplified tree")
	}
}

// commitIsHead reports whether --commit resolves to HEAD; an unresolvable ref counts as not HEAD.
func commitIsHead(ctx context.Context, root, commit string) bool {
	c, err := proc.RunGit(ctx, root, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	h, herr := proc.RunGit(ctx, root, "rev-parse", "HEAD")
	return err == nil && herr == nil && strings.TrimSpace(c) == strings.TrimSpace(h)
}

// review runs one ledgered round, a diff round or a concept lens round, and prints it unless the format is JSON.
func (d *reviewLoop) review(ctx context.Context, stat *loopRoundStat) error {
	step := d.reviewDiff
	if d.o.Concept != "" {
		step = d.reviewConcept
	}
	if err := step(ctx, stat); err != nil {
		return err
	}
	r, model := &d.st.Rounds[len(d.st.Rounds)-1], ""
	for _, v := range r.Reviewers { // the first model any reviewer reports
		model = cmp.Or(model, v.Model)
	}
	loopLogf("round %d reviewed by %s, model %s", stat.N, reviewerLabels(reviewerList(d)), cmp.Or(model, "unreported"))
	if d.o.Format != helptext.JSON {
		printRound(&d.st, r, helptext.Text)
	}
	return nil
}

// reviewDiff runs one diff round: a new ledger from the scope flags first, then resumed by id.
func (d *reviewLoop) reviewDiff(ctx context.Context, stat *loopRoundStat) error {
	o := ReviewOptions{Uncommitted: d.o.Uncommitted, Base: d.o.Base, Commit: d.o.Commit, Round: cmp.Or(d.st.ID, "new"),
		Format: helptext.JSON}
	rs := slices.Clone(reviewerList(d))
	for i, r := range rs {
		ro, err := reviewModelOptions(r.Agent, ReviewOptions{Model: r.Model})
		if err != nil {
			return err
		}
		rs[i].Model = ro.Model
	}
	dctx, cancel := context.WithTimeout(ctx, reviewDiffTimeout)
	st, diff, snap, err := openReview(dctx, d.root, d.cwd, o)
	// a --commit scope's diff would miss simplify's edits: once simplify edited, round 1 diffs the tree by ledger id
	if err == nil && o.Commit != "" && o.Round == "new" && d.simp != nil && d.simp.Files > 0 {
		st, diff, snap, err = openReview(dctx, d.root, d.cwd, ReviewOptions{Round: st.ID})
	}
	cancel()
	if err != nil {
		return err
	}
	st.Bar = d.o.Fix // set before the round is saved, so a reload sees the loop's bar
	st, usage, err := recordDiffRound(rs, st, diff, snap, nil, o)
	addTokens(d.job, stat, usage)
	if err != nil {
		return err
	}
	d.st, err = updateReview(st.ID, func(s *reviewFile) error {
		r := &s.Rounds[len(s.Rounds)-1]
		r.Phase = cmp.Or(d.o.Phase, phaseOther)
		r.Family = roundFamilies(r.Reviewers)
		return nil
	})
	return err
}

// addTokens counts a reviewer's usage into the round's stat and the detached job's record.
func addTokens(job *agent.Record, stat *loopRoundStat, u wire.Usage) {
	stat.ReviewTokens = usageTokens(u)
	addReviewUsage(job, u)
}

// reviewConcept runs one lens round over the concept on the loop's ledger, opened on the first round.
func (d *reviewLoop) reviewConcept(ctx context.Context, stat *loopRoundStat) error {
	name := d.reviewer.Agent
	o, err := reviewModelOptions(name, ReviewOptions{Model: d.reviewer.Model, Format: helptext.JSON})
	if err != nil {
		return err
	}
	if d.st.ID == "" {
		if d.st, err = openLensLedger(ctx, d.root, d.cwd, "new"); err != nil {
			return err
		}
	}
	d.st.Bar = d.o.Fix
	st, usage, err := lensRound(name, d.lens, d.st, o)
	addTokens(d.job, stat, usage)
	if err != nil {
		return err
	}
	d.st = st
	return nil
}

// latest is the last round's findings left after drop removes some; never nil, so JSON prints [].
func (d *reviewLoop) latest(drop func(roundFinding) bool) []roundFinding {
	if len(d.st.Rounds) == 0 {
		return []roundFinding{}
	}
	return slices.DeleteFunc(slices.Clone(d.st.Rounds[len(d.st.Rounds)-1].Findings), drop)
}

// openFindings are the latest round's findings with no resolution yet.
func (d *reviewLoop) openFindings() []roundFinding {
	return d.latest(func(f roundFinding) bool { return f.Resolution != "" })
}

// lastOpen is the last round's findings not settled: what the main session still owns.
func (d *reviewLoop) lastOpen() []roundFinding { return d.latest(settledRes) }

// fix triages the open findings read-only, then edits for the ones triaged fix; done is true when a step failed.
func (d *reviewLoop) fix(ctx context.Context, stat *loopRoundStat) (string, bool) {
	open := d.openFindings()
	if len(open) == 0 { // a not-run reviewer left nothing to fix: the next round reviews again
		return "", false
	}
	fixRoot := cmp.Or(d.conceptDir, d.root)
	before := contentSnapshot(fixRoot, fixFiles(d.conceptRel, open))
	outs, err := d.triage(ctx, stat, open, fixRoot, before)
	if err == nil {
		err = editFixes(ctx, d, stat, open, outs)
	}
	if err != nil {
		loopLogf("fixer %s: %v", d.fixer, err)
		return stopFixerFailed, true
	}
	if err := d.apply(outs, open, changedFiles(ctx, fixRoot, before)); err != nil {
		loopLogf("ledger: %v", err)
		return stopFixerFailed, true
	}
	return "", false
}

// fixFiles is what a fix is judged on: the concept file in a concept loop, else each finding's own file.
func fixFiles(concept string, open []roundFinding) []string {
	if concept != "" {
		return []string{concept}
	}
	files := make([]string, len(open))
	for i, f := range open {
		files[i] = f.File
	}
	return files
}

// diffFiles is the sorted repo-relative files of the diff since base, read-only.
func diffFiles(ctx context.Context, cwd, base string) ([]string, error) {
	dctx, cancel := context.WithTimeout(ctx, reviewDiffTimeout)
	defer cancel()
	out, err := diffSince(dctx, cwd, base)
	if err != nil {
		return nil, err
	}
	files := fileList(sections(out))
	files = slices.DeleteFunc(files, func(f string) bool { return f == "(preamble)" })
	slices.Sort(files)
	return slices.Compact(files), nil
}

// triage is the read-only ask: one typed outcome per open finding; a change to any file is an error for the round.
func (d *reviewLoop) triage(ctx context.Context, stat *loopRoundStat, open []roundFinding, fixRoot string,
	before map[string]string) ([]fixOutcome, error) {
	loopLogf("triage %d finding(s) on %s", len(open), d.fixer)
	outs, usage, err := d.runFixer(triagePrompt(d.root, d.lens.concept, open, nativeSchema(d.fixer)), true)
	addFixTokens(d.job, stat, usage)
	if err != nil {
		return nil, err
	}
	var changed []string
	for f := range changedFiles(ctx, fixRoot, before) {
		changed = append(changed, f)
	}
	if slices.Sort(changed); len(changed) > 0 {
		return nil, fmt.Errorf("the read-only triage changed %s", strings.Join(slices.Compact(changed), ", "))
	}
	return outs, nil
}

// editFixes is the writable ask for the findings triaged fix, skipped when none; the write policy guards it.
func editFixes(ctx context.Context, d *reviewLoop, stat *loopRoundStat, open []roundFinding, outs []fixOutcome) error {
	var fixes []roundFinding
	var plans []string
	for _, f := range open {
		if i := slices.IndexFunc(outs, func(x fixOutcome) bool { return x.ID == f.ID && x.Action == "fix" }); i >= 0 {
			fixes, plans = append(fixes, f), append(plans, outs[i].Plan)
		}
	}
	if len(fixes) == 0 {
		return nil
	}
	loopLogf("fixing %d finding(s) on %s", len(fixes), d.fixer)
	check := d.conceptOnly(ctx)
	_, usage, err := d.runFixer(editPrompt(d.root, d.lens.concept, fixes, plans), false)
	addFixTokens(d.job, stat, usage)
	if err == nil {
		err = check()
	}
	return err
}

// addFixTokens counts one fixer ask into the round's fix tokens and the detached job's record.
func addFixTokens(job *agent.Record, stat *loopRoundStat, u wire.Usage) {
	stat.FixTokens += usageTokens(u)
	addReviewUsage(job, u)
}

// runFixer dispatches one fixer ask; typed asks return their per-finding outcomes, the edit ask none.
func (d *reviewLoop) runFixer(prompt string, typed bool) ([]fixOutcome, wire.Usage, error) {
	schema := ""
	if typed && nativeSchema(d.fixer) {
		schema = fixOutcomesSchema
	}
	env, err := askLeaf(d.fixer, d.root, agent.WithFix(prompt, cmp.Or(d.o.Fix, defaultFixBar)), schema)
	if err != nil {
		return nil, wire.Usage{}, err
	}
	u := derefUsage(env.Usage)
	if env.Error != nil && env.Error.Kind != "schema" { // a schema miss still fixed files: read its lines
		return nil, u, fmt.Errorf("%s: %s", env.Error.Kind, env.Error.Message)
	}
	if !typed {
		return nil, u, nil
	}
	if len(env.Structured) > 0 && nativeSchema(cmp.Or(env.Runner, env.Agent)) {
		rows, _, err := wire.Decode[fixRows](string(env.Structured))
		if err == nil {
			return rows.Outcomes, u, nil
		}
		loopLogf("fixer outcomes failed their schema (%v); reading answer lines", err)
	}
	return parseFixLines(env.Answer), u, nil
}

// askLeaf runs one writable leaf with tools in root and returns its envelope; schema "" asks for none.
func askLeaf(agentName, root, prompt, schema string) (wire.Envelope, error) {
	args := []string{"--agent", agentName, "--format", "json", "--tools", "--workdir", root}
	if schema != "" {
		args = append(args, "--output-schema", schema)
	}
	var out bytes.Buffer
	rc := reviewAskCmd(append(args, "--", prompt), &out)
	var env wire.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		return env, fmt.Errorf("exit %d, no envelope: %w", rc, err)
	}
	return env, nil
}

// triagePrompt is the read-only ask's task: decide fix, contest or escalate per finding and edit nothing.
func triagePrompt(root, concept string, open []roundFinding, native bool) string {
	target := "the working tree at " + root
	if concept != "" {
		target = "the concept file " + concept + " (repo files under " + root + " are evidence only)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Mode: read-only review\n\nDecide how %s answers each review finding below; edit nothing. "+
		"fix: say the intended change in one line (plan); it must not restore code the diff under review removed. "+
		"A finding whose only fix would restore removed code is contest or escalate with a repo-relative path:line cite. "+
		"A finding you judge wrong: contest it with a path:line that shows why. One you cannot fix safely: escalate it. "+
		"A finding outside the changed lines may be a regression the change caused at an unchanged caller: fix or escalate it.\n"+
		"Answer every finding below: none may be left without an outcome.\n"+
		"\nFindings (id severity file:line claim):\n", target)
	writeFindings(&b, open, nil)
	if native {
		b.WriteString("\nAnswer with outcomes: one per finding id, action fix|contest|escalate, plan for fix, cite path:line for contest.\n")
	} else {
		b.WriteString("\nEnd your answer with one line per finding, exactly `<id> fix <one-line plan>`, " +
			"`<id> contest <path:line>` or `<id> escalate`.\n")
	}
	return b.String()
}

// fixerNoTests is the leaf rule every fixer prompt carries.
const fixerNoTests = "Write no tests, run no test of any shape, run no benchmark; propose a test case in your answer instead."

// editPrompt is the writable ask's task: only the findings triaged fix, each with its plan line.
func editPrompt(root, concept string, fixes []roundFinding, plans []string) string {
	var b strings.Builder
	if concept == "" {
		fmt.Fprintf(&b, "Apply each planned change below in the working tree at %s and edit nothing else. Check your edits "+
			"with compile and vet only; "+fixerNoTests+" Never git stash, checkout, reset, restore or commit.\n", root)
	} else {
		fmt.Fprintf(&b, "Apply each planned change below to the concept file %s, the only file you may write; never edit any "+
			"other file under %s. "+fixerNoTests+" Never git stash, checkout, reset, restore or commit.\n", concept, root)
	}
	b.WriteString("\nFindings (id severity file:line claim, then the plan):\n")
	writeFindings(&b, fixes, plans)
	return b.String()
}

// writeFindings lists one finding per line, each followed by its plan line when plans is given.
func writeFindings(b *strings.Builder, fs []roundFinding, plans []string) {
	for i, f := range fs {
		fmt.Fprintf(b, "%s %s %s:%d %s\n", f.ID, f.Severity, f.File, f.Line, oneLine(f.Claim))
		if i < len(plans) {
			fmt.Fprintf(b, "  plan: %s\n", oneLine(plans[i]))
		}
	}
}

// parseFixLines reads "<id> fix|contest <cite>|escalate" lines; a later line for an id replaces an earlier one.
func parseFixLines(answer string) []fixOutcome {
	var outs []fixOutcome
	for l := range strings.Lines(answer) {
		m := fixLineRE.FindStringSubmatch(strings.ReplaceAll(l, "`", ""))
		if m == nil {
			continue
		}
		x := fixOutcome{ID: m[1], Action: m[2]}
		if x.Action == "fix" {
			x.Plan = m[3]
		} else {
			x.Cite, _, _ = strings.Cut(m[3], " ")
		}
		if i := slices.IndexFunc(outs, func(o fixOutcome) bool { return o.ID == x.ID }); i >= 0 {
			outs[i] = x
		} else {
			outs = append(outs, x)
		}
	}
	return outs
}

// apply resolves each answered open finding under the ledger lock; an unanswered or refused one stays open.
func (d *reviewLoop) apply(outs []fixOutcome, open []roundFinding, changed map[string][]hunk) error {
	byID := map[string]fixOutcome{}
	for _, x := range outs {
		if !slices.ContainsFunc(open, func(f roundFinding) bool { return f.ID == x.ID }) {
			loopLogf("%s: not an open finding of this round; ignored", x.ID)
			continue
		}
		byID[x.ID] = x
	}
	st, err := updateReview(d.st.ID, func(s *reviewFile) error {
		s.Bar = d.o.Fix
		for _, f := range open {
			if x, ok := byID[f.ID]; ok {
				d.applyOne(s, f, x, changed)
			} else {
				loopLogf("%s: no answer from the fixer; stays open", f.ID)
			}
		}
		return nil
	})
	if err == nil {
		d.st = st
	}
	return err
}

// applyOne resolves one finding; a fix needs a change in its file this round and records the nearest changed hunk.
func (d *reviewLoop) applyOne(s *reviewFile, f roundFinding, x fixOutcome, changed map[string][]hunk) {
	file := fixFiles(d.conceptRel, []roundFinding{f})[0] // a concept loop judges every fix on the concept file
	hunks, touched := changed[file]
	switch {
	case x.Action == "fix" && !touched:
		loopLogf("%s: marked fixed but %s did not change", f.ID, file)
		return
	case x.Action == "fix" && strings.HasSuffix(file, "_test.go"):
		loopLogf("%s: marked fixed but only %s, a test file, changed; the fixer writes no tests", f.ID, file)
		return
	}
	if err := s.resolve(d.root, f.ID, x.Action, x.Cite); err != nil {
		loopLogf("%s: stays open: %v", f.ID, err)
		return
	}
	if x.Action == "fix" {
		if err := s.recordFix(f.ID, nearestSpan(file, f, hunks)); err != nil {
			loopLogf("%s: %v", f.ID, err)
		}
	}
	loopLogf("%s: %s", f.ID, x.Action)
}

// contentSnapshot is the content of each repo-relative file, "" for a missing one; a non-local path is skipped.
func contentSnapshot(root string, files []string) map[string]string {
	m := map[string]string{}
	for _, f := range files {
		if _, seen := m[f]; seen || !filepath.IsLocal(f) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(root, f))
		m[f] = string(b)
	}
	return m
}

// hunk is one range of a zero-context diff: its first new-side line and the lines it adds and removes.
type hunk struct{ start, added, removed, old int }

// changedFiles maps each snapshotted file whose content now differs to the hunks between its old and new content.
func changedFiles(ctx context.Context, root string, before map[string]string) map[string][]hunk {
	out := map[string][]hunk{}
	for file, old := range before {
		b, _ := os.ReadFile(filepath.Join(root, file))
		if string(b) != old {
			out[file] = diffHunks(ctx, old, string(b))
		}
	}
	return out
}

// diffHunks is the hunks of `git diff --no-index --unified=0` between two contents; nil when git fails.
func diffHunks(ctx context.Context, before, after string) []hunk {
	dir, err := os.MkdirTemp("", "review-span-")
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(dir) }()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if os.WriteFile(a, []byte(before), 0o600) != nil || os.WriteFile(b, []byte(after), 0o600) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reviewDiffTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--no-ext-diff", "--no-color", "--unified=0", "--", a, b)
	cmd.Env = proc.GitEnv()
	out, _ := cmd.Output() // exit 1 means "differs": the ranges are still on stdout
	var hunks []hunk
	for l := range strings.Lines(string(out)) {
		if strings.HasPrefix(l, "@@ ") {
			start, added := hunkSide(l, "+")
			old, removed := hunkSide(l, "-")
			hunks = append(hunks, hunk{start, added, removed, old})
		}
	}
	return hunks
}

// hunkSide reads "<sign>c,d" from a hunk header "@@ -a,b +c,d @@"; d defaults to 1 and a bad header to line 1.
func hunkSide(head, sign string) (start, n int) {
	for f := range strings.FieldsSeq(head) {
		rest, ok := strings.CutPrefix(f, sign)
		if !ok {
			continue
		}
		a, b, has := strings.Cut(rest, ",")
		start, n = 1, 1
		if v, err := strconv.Atoi(a); err == nil {
			start = v
		}
		if v, err := strconv.Atoi(b); has && err == nil {
			n = v
		}
		if n > 0 { // a zero-length side names the line before the change, which may be 0
			start = max(start, 1)
		}
		return start, n
	}
	return 1, 1
}

// nearestSpan is the hunk of file closest to f's line; a file changed with no surviving hunk uses f's own line.
func nearestSpan(file string, f roundFinding, hunks []hunk) fixSpan {
	best := fixSpan{File: f.File, Start: max(f.Line, 1), End: max(f.Line, 1)}
	dist := -1
	for _, h := range hunks {
		s := fixSpan{File: file, Start: h.start, End: max(h.start+h.added-1, h.start)}
		d := 0
		switch {
		case f.Line < s.Start:
			d = s.Start - f.Line
		case f.Line > s.End:
			d = f.Line - s.End
		}
		if dist < 0 || d < dist {
			best, dist = s, d
		}
	}
	return best
}

// goPackages is "./<dir>" for each existing Go package directory the diff since base touches, sorted.
func goPackages(ctx context.Context, root, cwd, base string) ([]string, error) {
	files, err := diffFiles(ctx, cwd, base)
	if err != nil {
		return nil, err
	}
	var pkgs []string
	for _, file := range files {
		dir := filepath.ToSlash(filepath.Dir(file))
		if !strings.HasSuffix(file, ".go") || slices.Contains(pkgs, "./"+dir) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(root, dir)); err == nil && fi.IsDir() {
			pkgs = append(pkgs, "./"+dir)
		}
	}
	slices.Sort(pkgs)
	return pkgs, nil
}

// testCommand is the one test run the main session owes: the Go packages the ledger's diff touches.
func (d *reviewLoop) testCommand(ctx context.Context) string {
	pkgs, err := goPackages(ctx, d.root, d.cwd, cmp.Or(d.st.Base, d.st.Head))
	if err != nil {
		return "none (diff unreadable: " + err.Error() + ")"
	}
	if len(pkgs) == 0 {
		return "none (no Go package touched)"
	}
	return rtkwrap.ForModel(ctx, "go test "+strings.Join(pkgs, " "), d.root)
}

// redesignNext is the one command that dispatches a Plan leaf on the ledger and the diff; the session names the plan.
func redesignNext(root string, st *reviewFile) string {
	task := fmt.Sprintf("Round 3 left MEDIUM+ findings open. Read the attached ledger and the diff (git -C %s diff %s), "+
		"read the plan this change belongs to, and recommend one redesign. Edit no plan.", root, cmp.Or(st.Base, st.Head))
	return "claude-code agents ask --agent Plan --attach " + filepath.Join(reviewDir(), st.ID+".json") + " " + strconv.Quote(task)
}

// finish prints the outcome and returns 0 only on a clean stop.
func (d *reviewLoop) finish(ctx context.Context, stop string) int {
	rc := providers.ExitFindings
	if stop == "clean" {
		rc = 0
	}
	out := reviewLoopOut{Ledger: d.st.ID, Rounds: d.stats, Simplify: d.simp, SimpFail: d.simpFailed, Stop: stop, Open: d.lastOpen()}
	if d.o.Concept != "" {
		out.Concept = d.lens.concept
		out.Next = "claude-code " + d.reviewer.Agent + " review --concept " + strconv.Quote(d.lens.concept) +
			" --round " + d.st.ID + " --format plan"
	} else {
		out.Test = d.testCommand(ctx)
	}
	switch stop {
	case "redesign":
		out.Next = redesignNext(d.root, &d.st)
	case stopFinal:
		out.Next = selfRerun(d.o)
	case stopHandover:
		out.Next = handoverNext(d.o, d.st.ID)
	}
	var err error
	if d.o.Format == helptext.JSON {
		err = helptext.WriteJSON(os.Stdout, out)
	} else {
		_, err = fmt.Fprint(os.Stdout, loopText(&d.st, out))
	}
	if err != nil {
		return helptext.Fail("review loop: %v", err)
	}
	if path, err := writeReviewReport(&d.st); err == nil {
		fmt.Fprintf(os.Stderr, "report: %s\n", path)
	}
	return rc
}

// loopText is the loop's text result: the simplify stage, ledger status, open findings, round costs and next step.
func loopText(st *reviewFile, out reviewLoopOut) string {
	var b strings.Builder
	writeSimplify(&b, out.Simplify)
	if out.SimpFail {
		b.WriteString("simplify: failed; see the log above\n")
	}
	b.WriteString(st.status())
	for _, f := range bySeverity(out.Open) {
		fmt.Fprintf(&b, "open %s %s %s:%d %s\n", f.Severity, f.ID, f.File, f.Line, oneLine(f.Claim))
	}
	for _, s := range out.Rounds {
		fmt.Fprintf(&b, "round %d: review %d tokens, fix %d tokens, %s\n", s.N, s.ReviewTokens, s.FixTokens,
			(time.Duration(s.Ms) * time.Millisecond).Round(time.Second))
	}
	fmt.Fprintf(&b, "loop stop: %s\nledger: %s\n", out.Stop, out.Ledger)
	if out.Concept != "" {
		fmt.Fprintf(&b, "concept: %s\nnext: %s\n", out.Concept, out.Next)
	} else {
		fmt.Fprintf(&b, "test (main session, once): %s\n", out.Test)
		if out.Next != "" {
			fmt.Fprintf(&b, "next: %s\n", out.Next)
		}
	}
	return b.String()
}

// spawnReviewLoop detaches this same loop (minus --background) as one job the caller reads with agents result -f.
func spawnReviewLoop(o ReviewLoopOptions) int {
	return spawnJob("review loop", cmp.Or(o.Fixer, agentid.Claude), fmt.Sprintf("review loop --mode %s, %d round(s)", o.Mode, o.Rounds),
		fmt.Sprintf("round 0/%d", o.Rounds), o.Format, func(id string) ([]string, []string) {
			argv := append([]string{"review", "loop"}, slices.DeleteFunc(slices.Clone(o.Args), isBackgroundFlag)...)
			return append(argv, "--job", id), nil
		})
}

// closeLoopJob closes a detached loop's job record, when there is one; only err fails it.
func closeLoopJob(job *agent.Record, err error) {
	if job != nil {
		finishSplitReview(job, err)
	}
}
