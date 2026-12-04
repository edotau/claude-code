package loop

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
	"github.com/edotau/claude-code/internal/agent/pipeline"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/review/bench"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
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
	ResolveAgent              string // --resolve-agent: conflict resolver when landing (default: fixer)
	Land                      bool   // --land: land a clean reviewed linked worktree
	Phase                     string // other (default), self (fixer's family, capped like the rest) or final (one other-family round)
	Rounds, Reviewers         int    // Reviewers: 1-5 override (0 = auto 2-3 by diff; >=4 shards large diffs)
	Uncommitted               bool
	Base, Commit, Format, Pkg string
	Concept, Lens             string // --concept file reviewed through --lens ids|all
	Paths, Args               []string
	DryRun, Background        bool
	Level                     fixBar // --level: the least severe level reported and fixed; zero is the default bar
	Fix                       bool   // --fix: fix findings and review again; false reports one round and edits nothing
	Compete                   int    // --compete N: from round N the fix pass is two fixers, a judge picks one; 0 = off
	Simplify                  bool   // the simplify stage, run to completion before round 1's review
	Job                       string // internal: the job record a detached loop closes
	Reserved                  string // internal, bench: the commit sha whose loop slot the post-commit worker reserved
}

// fixOutcome is the fixer's typed answer for one finding; its schema is generated from it.
type fixOutcome struct {
	ID     string `json:"id"`
	Action string `json:"action" jsonschema:"enum=fix|contest|escalate"`
	Cite   string `json:"cite,omitempty" jsonschema:"description=path:line only; put rationale in reason"`
	Reason string `json:"reason,omitempty" jsonschema:"description=optional explanation of a contest cite"`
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
	Stages   []stageTime     `json:"stages,omitempty"`
	Simplify *simplifyOut    `json:"simplify,omitempty"`
	SimpFail bool            `json:"simplify_failed,omitempty"`
	Stop     string          `json:"stop"`
	Open     []roundFinding  `json:"open"`
	Test     string          `json:"test"`
	Concept  string          `json:"concept,omitempty"`
	Next     string          `json:"next,omitempty"`
}
type reviewLoop struct {
	o            ReviewLoopOptions
	root, cwd    string
	reviewer     Reviewer   // the first reviewer; the concept loop's only one
	reviewers    []Reviewer // every reviewer of a round, run at once; empty means just reviewer
	base         string     // the commit the diff starts from, read once
	fixer        string
	st           reviewFile
	stats        []loopRoundStat
	stageTimes   []stageTime   // stage times not yet in the ledger: those measured before round 1 opened it
	job          *agent.Record // a detached loop's job record: progress and summed usage; nil in the foreground
	lens         lensInput     // a concept loop's checked concept and lenses
	conceptDir   string        // the root conceptRel is under: the repo, or the file's own directory outside it
	conceptRel   string        // the concept file, the fixer's only writable target; "" in a diff loop
	simp         *simplifyOut
	simpFailed   bool
	roundStart   time.Time             // when the running round began; the fix pass extends that round's duration
	roundOutcome pipeline.StageOutcome // the last review round's outcome, which the stage reports for its dispatches
	loopStop     string                // the reported stop once review passed: clean, final, or what the recheck made of it
	rechecked    bool                  // the simplify gate was re-run after the rounds
	landErr      error                 // the land stage's failure, reported after the loop's result prints
	fallbacks    map[string][]Reviewer // each reviewer's ordered successors, from its dispatch's routes
	landTest     *earlyLandTest        // the land test started beside round 1; nil when none runs
	quorum       int                   // completed reviewers that end a round; 0 = all (no spare was dispatched)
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

func loopExitErr(rc int, format string, a ...any) error {
	if rc == 0 {
		return nil
	}
	return fmt.Errorf(format, a...)
}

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
		return fmt.Errorf("--rounds is at most %d in review mode: a diff still not clean after %d rounds goes to the main session, "+
			"not another round", DefaultReviewLoopRounds, DefaultReviewLoopRounds)
	case o.Mode != loopModeReview:
		return fmt.Errorf("--mode %q: want review or bench", o.Mode)
	case o.Pkg != "" || len(o.Paths) > 0 || o.Reserved != "":
		return errors.New("--path, --pkg and --reserved go with --mode bench")
	}
	_, err := parseScope(o.Uncommitted, o.Base, o.Commit, false)
	return err
}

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
	if o.Agent != "" || o.Fixer != "" || o.Uncommitted || o.Base != "" || o.Commit != "" || o.Land || o.ResolveAgent != "" {
		return errors.New("--mode bench takes --rounds, --path and --pkg only; the bench loop picks its own leaves")
	}
	if o.Format == helptext.JSON {
		return errors.New("--mode bench prints the bench loop's text report; drop --format json")
	}
	return nil
}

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
	d.joinLandTest(true) // a loop that did not land leaves no test running
	if err != nil {
		closeLoopJob(job, err)
		return helptext.Fail("review loop: %v", err)
	}
	if !d.rechecked { // the pipeline stopped before its recheck stage
		stop = d.settleSimplify(ctx, stop)
	}
	return finishReviewLoop(ctx, d, job, stop)
}

// settleSimplify re-runs the simplify gate after the rounds and turns a clean stop into a failure when it still fails.
func (d *reviewLoop) settleSimplify(ctx context.Context, stop string) string {
	d.rechecked = true
	stop = recheckSimplify(ctx, d, stop)
	if d.simpFailed {
		loopLogf("simplify failed; its edits to the tree, if any, stay")
		if stop == "clean" {
			stop = stopSimplifyFailed
		}
	}
	return stop
}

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

func conceptPlace(root, concept string) (dir, rel string) {
	if r, err := filepath.Rel(paths.Canon(root), paths.Canon(concept)); err == nil && filepath.IsLocal(r) {
		return root, filepath.ToSlash(r)
	}
	return filepath.Dir(concept), filepath.Base(concept)
}

// pickReviewers is --agent's comma list, else the pi runner for a concept loop, else other families than the fixer's.
func (d *reviewLoop) pickReviewers(ctx context.Context) error {
	if d.o.Agent != "" || d.o.Concept != "" {
		return pickExplicitReviewers(d)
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
	roster := rosterHops(d.fixer, rosterCands(ctx))
	hops = mergeReviewHops(roster, hops)
	want := reviewerCount(ctx, d)
	d.reviewers = pickReviewers(author, hops, want)
	if d.o.Reviewers > 0 {
		d.reviewers = fillReviewerTiers(d.reviewers, want)
	} else if d.o.Phase != phaseFinal {
		d.reviewers, d.quorum = withSpare(d.reviewers, author, hops, want)
	}
	if n := len(d.reviewers); n < want && !d.reviewers[0].SameFamily {
		fmt.Fprintf(os.Stderr, "review loop: %d other-family reviewer ready (wanted %d)\n", n, want)
	}
	d.reviewer = d.reviewers[0]
	return nil
}

// withSpare adds one other-family reviewer and the quorum want, so a round skips its slowest; else picked and 0.
func withSpare(picked []Reviewer, author string, hops []Reviewer, want int) ([]Reviewer, int) {
	more := pickReviewers(author, hops, want+1)
	if len(more) <= want || slices.ContainsFunc(more, func(r Reviewer) bool { return r.SameFamily }) {
		return picked, 0
	}
	return more, want
}

// quorumNote is the dry run's note that a spare reviewer was picked, "" when every reviewer must complete.
func quorumNote(quorum int) string {
	if quorum == 0 {
		return ""
	}
	return fmt.Sprintf(" (a round goes on once %d completed)", quorum)
}

// mergeReviewHops preserves each roster agent's own route over a foreign ladder's fallback route.
func mergeReviewHops(roster, fallback []Reviewer) []Reviewer {
	seen := make(map[string]bool, len(roster))
	for _, r := range roster {
		seen[r.Agent] = true
	}
	hops := slices.Clone(roster)
	for _, r := range fallback {
		if !seen[r.Agent] {
			hops = append(hops, r)
		}
	}
	return hops
}

func pickExplicitReviewers(d *reviewLoop) error {
	for name := range strings.SplitSeq(cmp.Or(d.o.Agent, agentid.Claude), ",") {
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

func (d *reviewLoop) baseRef(ctx context.Context) (string, error) {
	if d.base == "" {
		d.base = cmp.Or(d.st.Base, d.st.Head)
	}
	if d.base == "" {
		head, _ := headOf(ctx, d.root)
		scope, err := parseScope(d.o.Uncommitted, d.o.Base, d.o.Commit, false)
		if err != nil {
			return "", err
		}
		if d.base, err = scopeBase(ctx, d.cwd, laneScope(ctx, d.root, scope, d.o.Uncommitted), head); err != nil {
			d.base = ""
			return "", err
		}
	}
	if d.base == "" {
		return "", errors.New("the diff base is empty")
	}
	return d.base, nil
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
	if simplifiesIn(d.o, 1) && d.o.Phase != phaseFinal {
		simp = " + simplify before round 1's review"
	}
	fmt.Printf("review loop dry-run: %s\nrounds: %s\nreviewer count: %d%s\nlevel: %s\nreviewers: %s\n",
		what, roundsLine(d.o), len(rs), quorumNote(d.quorum)+simp, d.o.Level, reviewerLabels(rs))
	if d.o.Phase == phaseFinal || !d.o.Fix {
		fmt.Println("fix pass: none; open findings are reported for the session to resolve")
	} else {
		fmt.Printf("fixer: %s\nstep 1: read-only triage, outcomes by %s\n"+
			"step 2: edit only findings marked fix\n", d.fixer, how)
	}
	fmt.Printf("%s\nledger: %s\n", dryScope(d.o, d.lens), filepath.Join(reviewDir(), "<new id>.json"))
	if d.o.Concept == "" {
		ctx := context.Background()
		if base, err := d.baseRef(ctx); err == nil {
			fmt.Println(contextSizes(d.autoContext(ctx, base)))
		}
	}
	return 0
}

func dryScope(o ReviewLoopOptions, lens lensInput) string {
	if o.Concept != "" {
		ids := make([]string, len(lens.lenses))
		for i, l := range lens.lenses {
			ids[i] = l.ID
		}
		return fmt.Sprintf("concept: %s (the fixer's only writable file)\nlenses: %s",
			lens.concept, strings.Join(ids, ", "))
	}
	scope, _ := parseScope(o.Uncommitted, o.Base, o.Commit, false) // check already passed
	out := "scope: " + strings.TrimSpace(scope.Kind+" "+scope.Ref)
	if o.Phase == phaseFinal && o.Base != "" {
		out += "\nbefore review: merge --base " + o.Base + " into the lane"
	}
	if o.Phase == phaseFinal || o.Phase == phaseSelf {
		out += "\nsimplify: skipped in self and final phases"
	} else if !o.Simplify {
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

// run executes the loop's pipeline (review_pipeline.go) and names how it stopped.
func (d *reviewLoop) run(ctx context.Context) (string, error) {
	res, err := d.stageRunner().Run(ctx, d.pipeline(ctx))
	if err != nil {
		return "", err
	}
	return cmp.Or(d.loopStop, res.StopReason), nil // loopStop is set once the review stage passed
}

func (d *reviewLoop) simplifyFirst(ctx context.Context) error {
	for _, r := range reviewerList(d) {
		if _, err := reviewModelOptions(r.Agent, ReviewOptions{Model: r.Model}); err != nil {
			return err
		}
	}
	return d.simplify(ctx)
}

func (d *reviewLoop) review(ctx context.Context, stat *loopRoundStat) error {
	step := d.reviewDiff
	if d.o.Concept != "" {
		step = d.reviewConcept
	}
	if err := step(ctx, stat); err != nil {
		return err
	}
	r := &d.st.Rounds[len(d.st.Rounds)-1]
	var ran []string // who the ledger says reviewed: a quorum round leaves its cancelled reviewers out
	for _, v := range r.Reviewers {
		if v.Status == "completed" {
			ran = append(ran, v.Agent+" ("+cmp.Or(v.Model, "its default model")+")")
		}
	}
	if r.ran() == 0 { // every dispatch and its fallbacks failed: say so instead of listing reviewers that never ran
		loopLogf("round %d reviewed by nobody: %d reviewer(s) not run (%s)", stat.N, r.notRun(), reviewerLabels(reviewerList(d)))
	} else {
		loopLogf("round %d reviewed by %s", stat.N, strings.Join(ran, "; "))
	}
	if d.o.Format != helptext.JSON {
		printRound(&d.st, r, helptext.Text)
	}
	return nil
}

func (d *reviewLoop) reviewDiff(ctx context.Context, stat *loopRoundStat) error {
	o := ReviewOptions{Uncommitted: d.o.Uncommitted, Base: d.o.Base, Commit: d.o.Commit, Round: cmp.Or(d.st.ID, "new"),
		Format: helptext.JSON, NoShard: d.o.Phase == phaseFinal, Fallbacks: d.fallbacks, Quorum: d.quorum}
	rs := slices.Clone(reviewerList(d))
	for i, r := range rs {
		ro, err := reviewModelOptions(r.Agent, ReviewOptions{Model: r.Model})
		if err != nil {
			return err
		}
		rs[i].Model = ro.Model
	}
	st, diff, snap, err := openDiff(ctx, d.root, d.cwd, o, d.simp != nil && d.simp.Files > 0)
	if err != nil {
		return err
	}
	st, err = updateReview(st.ID, func(s *reviewFile) error {
		s.Bar, s.headSHA = d.o.Level, st.headSHA // the reload drops the unsaved round pin
		s.inheritSettled()
		return nil
	})
	if err != nil {
		return err
	}
	var files []string
	if base, err := d.baseRef(ctx); err == nil {
		auto, cleanup, err := contextFile(d.autoContext(ctx, base))
		defer cleanup()
		if err != nil {
			loopLogf("review context: %v", err)
		} else if auto != "" {
			files = []string{auto}
		}
	}
	st, usage, err := recordDiffRound(ctx, rs, st, diff, snap, files, o)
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

func openDiff(ctx context.Context, root, cwd string, o ReviewOptions, simplified bool) (reviewFile, []byte, string, error) {
	dctx, cancel := context.WithTimeout(ctx, reviewDiffTimeout)
	defer cancel()
	st, patch, snap, err := openReview(dctx, root, cwd, o)
	if err == nil && (o.Commit != "" || o.Base != "") && o.Round == "new" && simplified {
		return openReview(dctx, root, cwd, ReviewOptions{Round: st.ID})
	}
	return st, patch, snap, err
}

func addTokens(job *agent.Record, stat *loopRoundStat, u wire.Usage) {
	stat.ReviewTokens = u.Spent()
	addReviewUsage(job, u)
}

func (d *reviewLoop) reviewConcept(ctx context.Context, stat *loopRoundStat) error {
	name := d.reviewer.Agent
	o, err := reviewModelOptions(name, ReviewOptions{Model: d.reviewer.Model, Format: helptext.JSON})
	if err != nil {
		return err
	}
	if d.st.ID == "" {
		if d.st, err = openLensLedger(ctx, d.root, "new"); err != nil {
			return err
		}
	}
	d.st, err = updateReview(d.st.ID, func(s *reviewFile) error {
		s.Bar = d.o.Level
		s.inheritSettled()
		return nil
	})
	if err != nil {
		return err
	}
	st, usage, err := lensRound(name, d.lens, d.st, o)
	addTokens(d.job, stat, usage)
	if err != nil {
		return err
	}
	d.st = st
	return nil
}

func (d *reviewLoop) latest(drop func(roundFinding) bool) []roundFinding {
	if len(d.st.Rounds) == 0 {
		return []roundFinding{}
	}
	return slices.DeleteFunc(slices.Clone(d.st.Rounds[len(d.st.Rounds)-1].Findings), drop)
}

func (d *reviewLoop) openFindings() []roundFinding {
	return d.latest(func(f roundFinding) bool { return f.Resolution != "" })
}

func (d *reviewLoop) lastOpen() []roundFinding { return d.latest(settledRes) }

func (d *reviewLoop) fix(ctx context.Context, stat *loopRoundStat) (string, bool) {
	open := d.openFindings()
	if len(open) == 0 { // a not-run reviewer left nothing to fix: the next round reviews again
		return "", false
	}
	if stale, err := d.staleRound(ctx); err != nil {
		loopLogf("ledger: %v", err)
		return stopFixerFailed, true
	} else if stale {
		return "", false
	}
	fixRoot := cmp.Or(d.conceptDir, d.root)
	dirty, dirtyErr := dirtyPaths(ctx, d.root)
	before := contentSnapshot(fixRoot, fixFiles(d.conceptRel, open))
	outs, generated, err := editFindings(ctx, d, stat, open, fixRoot, before, dirtyErr == nil && len(dirty) == 0)
	if generated != nil && d.conceptDir == "" { // after any edit attempt, a failed fixer's surviving edits included
		err = errors.Join(err, refreshGenerated(d.root, generated))
	}
	if err != nil {
		loopLogf("fixer %s: %v", d.fixer, err)
		return stopFixerFailed, true
	}
	if d.conceptDir == "" {
		outs = d.retryUnchanged(ctx, stat, open, outs, fixRoot, before)
	}
	if err := d.apply(outs, open, changedFiles(ctx, fixRoot, before)); err != nil {
		loopLogf("ledger: %v", err)
		return stopFixerFailed, true
	}
	if err := d.commitFixes(ctx, dirty, dirtyErr); err != nil {
		loopLogf("%v", err)
		return stopFixerFailed, true
	}
	return "", false
}

// unchangedNote leads the one retry ask for findings the fixer marked fixed whose files did not change.
const unchangedNote = "Your last answer marked these findings fixed, but their files did not change: the edit was " +
	"denied or failed. Apply each fix now with the edit or write tool, one file at a time.\n\n"

// retryUnchanged asks once more for findings marked fixed whose files did not change, before a round re-reviews them.
func (d *reviewLoop) retryUnchanged(ctx context.Context, stat *loopRoundStat, open []roundFinding, outs []fixOutcome,
	fixRoot string, before map[string]string) []fixOutcome {
	changed := changedFiles(ctx, fixRoot, before)
	var again []roundFinding
	for _, f := range open {
		_, touched := changed[f.File]
		if !touched && slices.ContainsFunc(outs, func(x fixOutcome) bool { return x.ID == f.ID && x.Action == "fix" }) {
			again = append(again, f)
		}
	}
	if len(again) == 0 {
		return outs
	}
	loopLogf("%d finding(s) marked fixed left their files unchanged; asking %s once more", len(again), d.fixer)
	retried, usage, err := d.runFixer(d.root, unchangedNote+fixOncePrompt(d.root, d.lens.concept, again, nativeSchema(d.fixer)), true)
	addFixTokens(d.job, stat, usage)
	if err != nil {
		loopLogf("retry: %v; the findings stay open", err) // drop first answers: partial edits must not resolve them
		same := func(o fixOutcome) func(roundFinding) bool { return func(f roundFinding) bool { return f.ID == o.ID } }
		return slices.DeleteFunc(slices.Clone(outs), func(o fixOutcome) bool { return slices.ContainsFunc(again, same(o)) })
	}
	out := slices.Clone(outs)
	for _, x := range retried {
		if i := slices.IndexFunc(out, func(o fixOutcome) bool { return o.ID == x.ID }); i >= 0 {
			out[i] = x
		}
	}
	return out
}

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
	outs, usage, err := d.runFixer(d.root, triagePrompt(d.root, d.lens.concept, open, nativeSchema(d.fixer)), true)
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
	_, usage, err := d.runFixer(d.root, editPrompt(d.root, d.lens.concept, fixes, plans), false)
	addFixTokens(d.job, stat, usage)
	if err == nil {
		err = check()
	}
	return err
}

func addFixTokens(job *agent.Record, stat *loopRoundStat, u wire.Usage) {
	stat.FixTokens += u.Spent()
	addReviewUsage(job, u)
}

// runFixer dispatches one fixer ask; typed asks return their per-finding outcomes, the edit ask none.
func (d *reviewLoop) runFixer(root, prompt string, typed bool) ([]fixOutcome, wire.Usage, error) {
	schema := ""
	if typed && nativeSchema(d.fixer) {
		schema = fixOutcomesSchema
	}
	env, err := askLeaf(d.fixer, root, agent.WithFix(prompt, cmp.Or(d.o.Level, defaultFixBar)), schema)
	if err != nil {
		return nil, wire.Usage{}, err
	}
	u := env.Usage.Value()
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

func askLeaf(agentName, root, prompt, schema string) (wire.Envelope, error) {
	args := []string{"--agent", agentName, "--format", "json", "--tools", "--workdir", root}
	if schema != "" {
		args = append(args, "--output-schema", schema)
	}
	var out bytes.Buffer
	rc := reviewAskCmd(context.Background(), append(args, "--", prompt), &out)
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
		"A finding you judge wrong: contest it with a path:line that shows why. CRITICAL and HIGH are fixed, or contested "+
		"with a path:line only when factually wrong; only a MEDIUM may be escalated, a LOW left. "+
		"A finding outside the changed lines may be a regression the change caused at an unchanged caller: fix it.\n"+
		"Answer every finding below: none may be left without an outcome.\n"+
		"\nFindings (id severity file:line claim):\n", target)
	b.WriteString(findingTask(open))
	writeFindings(&b, open, nil)
	if native {
		b.WriteString("\nAnswer with outcomes: one per finding id, action fix|contest|escalate, plan for fix. " +
			"Cite is strictly path:line; put any rationale in Reason.\n")
	} else {
		b.WriteString("\nEnd your answer with one line per finding, exactly `<id> fix <one-line plan>`, " +
			"`<id> contest <path:line>` or `<id> escalate`.\n")
	}
	return b.String()
}

// fixerNoTests is every fixer prompt's leaf rule; a check chained after an edit script loses the edit on a deny.
const fixerNoTests = "Write no tests, run no test of any shape, run no benchmark; propose no test. Edit with the edit or " +
	"write tool, and run each check as its own command, never chained after an edit."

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
	b.WriteString(findingTask(fixes))
	writeFindings(&b, fixes, plans)
	return b.String()
}

func findingTask(fs []roundFinding) string {
	var paths []string
	for _, f := range fs {
		if f.File != "" && !slices.Contains(paths, f.File) {
			paths = append(paths, f.File)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return "Task: address the listed review findings.\nOwns: " + strings.Join(paths, ", ") + "\n"
}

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
			path, line, reason := leadingCite(m[3])
			if line > 0 {
				x.Cite, x.Reason = fmt.Sprintf("%s:%d", path, line), reason
			} else {
				x.Cite = m[3]
			}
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
		s.Bar = d.o.Level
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
	cite, reason := normalizeContest(x)
	if err := s.resolve(d.root, f.ID, x.Action, cite); err != nil {
		loopLogf("%s: stays open: %v", f.ID, err)
		return
	}
	recordFindingReason(s, f.ID, reason)
	if x.Action == "fix" {
		if err := s.recordFix(f.ID, nearestSpan(file, f, hunks)); err != nil {
			loopLogf("%s: %v", f.ID, err)
		}
	}
	loopLogf("%s: %s", f.ID, x.Action)
}

func normalizeContest(x fixOutcome) (cite, reason string) {
	cite, reason = x.Cite, strings.TrimSpace(x.Reason)
	if x.Action != "contest" {
		return cite, reason
	}
	if path, line, rest := leadingCite(cite); line > 0 {
		cite = fmt.Sprintf("%s:%d", path, line)
		if reason == "" {
			reason = strings.TrimSpace(rest)
		}
	}
	return cite, reason
}

func recordFindingReason(s *reviewFile, id, reason string) {
	if reason == "" {
		return
	}
	if rf := s.find(id); rf != nil {
		rf.Reason = reason
	}
	if n := len(s.Settled); n > 0 && s.Settled[n-1].ID == id {
		s.Settled[n-1].Reason = reason
	}
}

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

type hunk struct{ start, added, removed, old int }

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
		return max(start, min(n, 1)), n // a zero-length side names the line before the change, which may be 0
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

// landRecorded reports whether the ledger holds both the land-test and land stages, so a vanished lane means landed.
func (d *reviewLoop) landRecorded() bool {
	has := func(stage string) bool {
		return slices.ContainsFunc(slices.Concat(d.st.Stages, d.stageTimes), func(t stageTime) bool { return t.Stage == stage })
	}
	return has(stageLandTest) && has(stageLand)
}

// testCommand is the one test run the main session owes: the Go packages the ledger's diff touches.
func (d *reviewLoop) testCommand(ctx context.Context) string {
	if _, err := os.Stat(d.cwd); errors.Is(err, os.ErrNotExist) && d.landRecorded() { // --land removed the lane
		return "none (lane landed; the land test ran)"
	}
	pkgs, err := goPackages(ctx, d.root, d.cwd, cmp.Or(d.st.Base, d.st.Head))
	if err != nil {
		return "none (diff unreadable: " + err.Error() + ")"
	}
	if len(pkgs) == 0 {
		return "none (no Go package touched)"
	}
	return rtkwrap.ForModel(ctx, "go test "+strings.Join(pkgs, " "), d.root)
}

// loopResultCode treats an accepted final round as clean only when landing was requested.
func loopResultCode(d *reviewLoop, stop string) int {
	if stop == "clean" || d.o.Land && landable(d, stop) {
		return 0
	}
	return providers.ExitFindings
}

// finish prints the outcome and returns 0 on a clean stop or a landable final round.
func (d *reviewLoop) finish(ctx context.Context, stop string) int {
	rc := loopResultCode(d, stop)
	out := reviewLoopOut{Ledger: d.st.ID, Rounds: d.stats, Stages: d.st.Stages, Simplify: d.simp, SimpFail: d.simpFailed, Stop: stop, Open: reported(d.lastOpen(), d.o.Level)}
	if d.o.Concept != "" {
		out.Concept = d.lens.concept
		out.Next = "claude-code " + d.reviewer.Agent + " review --concept " + strconv.Quote(d.lens.concept) +
			" --round " + d.st.ID + " --format plan"
	} else {
		out.Test = d.testCommand(ctx)
	}
	switch stop {
	case stopHandover, stopFinal: // main fixes what is open itself; one final round then checks its fixes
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
	stop := out.Stop
	if n := len(st.Rounds); n > 0 && st.Rounds[n-1].ran() == 0 && len(st.Rounds[n-1].Reviewers) > 0 {
		stop += " (last round reviewed by nobody)"
	}
	fmt.Fprintf(&b, "loop stop: %s\nledger: %s\n", stop, out.Ledger)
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

func closeLoopJob(job *agent.Record, err error) {
	if job != nil {
		finishSplitReview(job, err)
	}
}
