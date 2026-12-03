package loop

import (
	"bufio"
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
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/gate"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/route"
)

// laneConflictResolver edits conflicted files in resolverDir; swapped in tests for deterministic runs.
var laneConflictResolver = runLaneConflictResolver

// warmLandTest is train.Warm; a test swaps it to keep `go test` out of a loop under test.
var warmLandTest = train.Warm

// earlyLandTest is the land test's packages running on the lane's HEAD while reviewers read the diff.
type earlyLandTest struct {
	cancel context.CancelFunc
	done   chan struct{}
	res    gate.Result
	ms     int64
}

// startLandTest runs once per loop, for a Go lane's committed diff: uncommitted edits are not in the tested commit.
func (d *reviewLoop) startLandTest(ctx context.Context) {
	top, main := paths.CheckoutOf(d.root)
	if d.landTest != nil || d.conceptDir != "" || d.o.Uncommitted || top == "" || top == main ||
		!paths.FileExists(filepath.Join(d.root, "go.mod")) {
		return
	}
	tip, err := gitx.New(d.root).RevParse(ctx, "HEAD")
	if err != nil {
		return
	}
	base := laneBaseOID(ctx, d.root, main, tip)
	ctx, cancel := context.WithCancel(ctx)
	t := &earlyLandTest{cancel: cancel, done: make(chan struct{})}
	d.landTest = t
	go func() {
		defer close(t.done)
		start := time.Now()
		t.res = warmLandTest(ctx, train.Config{MainDir: main}, filepath.Base(d.root), base, tip)
		t.ms = time.Since(start).Milliseconds()
	}()
}

// joinLandTest waits for the early land test (stop: ends one still running) and saves its time; a failure never stops.
func (d *reviewLoop) joinLandTest(stop bool) {
	t := d.landTest
	if t == nil || t.cancel == nil {
		return
	}
	finished := false
	select {
	case <-t.done:
		finished = true
	default:
	}
	if stop {
		t.cancel()
	}
	<-t.done
	t.cancel()
	t.cancel = nil // joined: a second call does nothing
	if stop && !finished {
		return
	}
	d.saveStage(stageTime{Stage: stageLandTest, Ms: t.ms})
	if t.res.Err != nil {
		out := t.res.Output
		loopLogf("early land test failed, the land test will show the same: %v\n%s", t.res.Err, out[max(0, len(out)-2000):])
	}
}

// finishReviewLoop reports the round and the land stage's failure, if any, then closes the job.
func finishReviewLoop(ctx context.Context, d *reviewLoop, job *agent.Record, stop string) int {
	rc := d.finish(ctx, stop)
	if d.landErr != nil { // the land stage ran before this report; its failure is the loop's
		closeLoopJob(job, d.landErr)
		return helptext.Fail("review loop: land: %v", d.landErr)
	}
	closeLoopJob(job, loopExitErr(rc, "review loop stopped: %s, %d open", stop, len(d.lastOpen())))
	return rc
}

// landable accepts a clean stop, or a final review leaving no open MEDIUM+ findings.
func landable(d *reviewLoop, stop string) bool {
	return stop == "clean" || stop == stopFinal && !slices.ContainsFunc(d.lastOpen(), func(f roundFinding) bool {
		return f.serious(defaultFixBar)
	})
}

// landReviewLoop routes reviewed lanes through the merge train.
func landReviewLoop(ctx context.Context, d *reviewLoop) error {
	repo, err := worktree.ResolveRepo(d.root)
	if err != nil {
		return err
	}
	if paths.CanonDeep(d.root) == paths.CanonDeep(repo.Main) { // no lane to land
		loopLogf("--land skipped: %s is the main checkout, not a linked worktree", d.root)
		return nil
	}
	out := os.Stdout
	if d.o.Format == helptext.JSON {
		out = os.Stderr // stdout already holds the single JSON result
	}
	return enqueueReviewedLane(ctx, repo, d, out)
}

// stampLaneReview writes a patch-id-keyed clean verdict into refs/lanes-review/ for a linked worktree.
func stampLaneReview(ctx context.Context, d *reviewLoop) error {
	top, main := paths.CheckoutOf(d.root)
	if top == "" || top == main {
		return nil
	}
	tipOID, err := gitx.New(d.root).RevParse(ctx, "HEAD")
	if err != nil {
		return err
	}
	baseOID := laneBaseOID(ctx, d.root, main, tipOID)
	return recordLaneVerdict(ctx, main, baseOID, tipOID, d)
}

func recordLaneVerdict(ctx context.Context, mainDir, baseOID, tipOID string, d *reviewLoop) error {
	st := review.NewStore(mainDir)
	patchID, err := st.PatchID(ctx, baseOID, tipOID)
	if err != nil || patchID == "" {
		return err
	}
	var reviewers []string
	if n := len(d.st.Rounds); n > 0 {
		for _, r := range d.st.Rounds[n-1].Reviewers {
			if r.Status != "not run" { // the verdict names who reviewed: empty when nobody did
				reviewers = append(reviewers, cmp.Or(r.Model, r.Agent))
			}
		}
	}
	return st.Record(ctx, tipOID, review.Verdict{
		PatchID:   patchID,
		Clean:     true,
		Round:     max(len(d.st.Rounds), 1),
		Reviewers: reviewers,
		CommitOID: tipOID,
	})
}

// AcceptResolvedFinal stamps the lane's verdict once the session resolved every MEDIUM+ finding of its final round.
func AcceptResolvedFinal(ctx context.Context, laneDir, mainDir, tipOID string) (int, error) {
	st, ok := newestLedger(laneDir)
	if !ok || len(st.Rounds) == 0 {
		return 0, nil
	}
	last := st.Rounds[len(st.Rounds)-1]
	if !finalCovers(ctx, st, last, laneDir, tipOID) {
		return 0, nil
	}
	resolved := 0
	for _, f := range last.Findings {
		switch {
		case !f.serious(defaultFixBar) && !f.serious(cmp.Or(st.Bar, defaultFixBar)): // below the land bar and the round's own
		case f.Resolution == "":
			return 0, nil // still open: the land bar holds as before
		default:
			resolved++
		}
	}
	if resolved == 0 { // a clean final round stamps its own verdict
		return 0, nil
	}
	return resolved, recordLaneVerdict(ctx, mainDir, laneBaseOID(ctx, laneDir, mainDir, tipOID), tipOID, &reviewLoop{st: st})
}

// finalCovers is a reviewed final round of the change being landed: same repo and lane base, tip built on what it read.
func finalCovers(ctx context.Context, st reviewFile, last reviewRound, laneDir, tipOID string) bool {
	if last.Phase != phaseFinal || last.ran() == 0 || last.ReviewedSHA == "" || st.sameRepo(ctx, laneDir) != nil {
		return false
	}
	g := gitx.New(laneDir)
	if base, err := g.RevParse(ctx, refs.WorktreeBaseRef); err != nil || base != cmp.Or(st.Base, st.Head) {
		return false
	}
	on, err := g.IsAncestor(ctx, last.ReviewedSHA, tipOID)
	return err == nil && on
}

// newestLedger is the most recently updated ledger opened in checkout dir.
func newestLedger(dir string) (reviewFile, bool) {
	var best reviewFile
	dir = paths.CanonDeep(dir)
	files, _ := filepath.Glob(filepath.Join(reviewDir(), "*.json"))
	for _, path := range files {
		b, err := os.ReadFile(path)
		var st reviewFile
		if err != nil || decodeTree(b, &st) == "" || paths.CanonDeep(st.Tree) != dir {
			continue
		}
		if best.ID == "" || st.Updated.After(best.Updated) {
			best = st
		}
	}
	return best, best.ID != ""
}

func laneBaseOID(ctx context.Context, laneDir, mainDir, tipOID string) string {
	g := gitx.New(laneDir)
	headOID, err := gitx.New(mainDir).RevParse(ctx, "HEAD")
	if oid, rerr := g.RevParse(ctx, refs.WorktreeBaseRef); rerr == nil && oid != "" {
		if err != nil || headOID == "" {
			return oid
		}
		return train.ReplayBase(ctx, g, oid, headOID, tipOID) // the verdict must cover the range the train replays
	}
	if err == nil && headOID != "" {
		if mb, err := g.MergeBase(ctx, headOID, tipOID); err == nil && mb != "" {
			return mb
		}
		return headOID
	}
	return ""
}

// enqueueReviewedLane enqueues the reviewed lane onto the index-free merge train with isolated conflict recovery.
func enqueueReviewedLane(ctx context.Context, repo *worktree.Repo, d *reviewLoop, out io.Writer) error {
	store, err := lane.OpenStore(repo.Main)
	if err != nil {
		return err
	}
	laneName := filepath.Base(d.root)
	tipOID, err := gitx.New(d.root).RevParse(ctx, "HEAD")
	if err != nil {
		return err
	}
	if err := stampLaneReview(ctx, d); err != nil {
		return fmt.Errorf("record review verdict: %w", err)
	}
	cfg := train.Config{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir, Out: os.Stderr,
	}
	// Avoid requeueing the rejected tip while its durable resolver is being used for recovery.
	previous, found, err := train.ReadEjection(ctx, store.MainDir, laneName)
	if err != nil {
		return err
	}
	if found && RecoverableEjection(previous, tipOID) {
		return recoverLaneConflict(ctx, store, cfg, d, laneName, tipOID, previous, out)
	}
	res, err := train.EnqueueAndRun(ctx, cfg, laneName, tipOID)
	if err != nil {
		return err
	}
	return handleLaneLandResult(ctx, store, cfg, d, laneName, tipOID, res, out, true)
}

// RecoverableEjection reports whether this tip has a conflict resolver worktree available for replay.
func RecoverableEjection(out train.Outcome, tipOID string) bool {
	return out.TipOID == tipOID && out.Conflict && out.ResolverDir != "" &&
		paths.FileExists(filepath.Join(out.ResolverDir, ".git"))
}

func handleLaneLandResult(ctx context.Context, store *lane.Store, cfg train.Config, d *reviewLoop,
	laneName, tipOID string, res train.EnqueueResult, out io.Writer, allowResolve bool,
) error {
	if !res.BecameLeader {
		var err error
		res, err = observeQueuedLandResult(ctx, store.MainDir, laneName, tipOID, res, out)
		if err != nil {
			return err
		}
	}
	printLoopTrainOutcomes(out, res)
	ejected, ok := findOutcome(res.Ejected, laneName)
	if !ok {
		if res.BecameLeader {
			if _, landed := findOutcome(res.Landed, laneName); !landed {
				_, _ = fmt.Fprintf(out, "deferred: %s (remains queued until parent lane lands)\n", laneName)
				return fmt.Errorf("lane %s deferred: remains queued until parent lane lands", laneName)
			}
		}
		return nil
	}
	if allowResolve && RecoverableEjection(ejected, tipOID) {
		return recoverLaneConflict(ctx, store, cfg, d, laneName, tipOID, ejected, out)
	}
	return fmt.Errorf("lane %s ejected: %s", laneName, ejected.Reason)
}

func observeQueuedLandResult(ctx context.Context, mainDir, laneName, tipOID string,
	res train.EnqueueResult, out io.Writer,
) (train.EnqueueResult, error) {
	_, _ = fmt.Fprintf(out, "queued: %s (leader pid %d lands it; check refs/lanes/%s/{landed,ejected})\n",
		laneName, res.LeaderPID, refs.TargetSlug(laneName))
	ejected, found, err := train.ReadEjection(ctx, mainDir, laneName)
	if err != nil {
		return res, err
	}
	if found && ejected.TipOID == tipOID {
		res.Ejected = append(res.Ejected, ejected)
		return res, nil
	}
	landedRef := refs.LandedRef(laneName)
	entries, err := refs.ListPrefix(ctx, mainDir, landedRef)
	if err != nil {
		return res, err
	}
	for _, entry := range entries {
		if entry.Ref == landedRef {
			// A lane can be reused; this receipt alone does not identify the newly queued tip.
			_, _ = fmt.Fprintf(out, "landed receipt: %s (%s)\n", laneName, shortOID(entry.OID))
		}
	}
	return res, nil
}

func printLoopTrainOutcomes(out io.Writer, res train.EnqueueResult) {
	for _, o := range res.Landed {
		_, _ = fmt.Fprintf(out, "landed:  %s (%s)\n", o.Lane, shortOID(o.AfterOID))
	}
	for _, o := range res.Ejected {
		_, _ = fmt.Fprintf(out, "ejected: %s: %s\n", o.Lane, o.Reason)
	}
}

func shortOID(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

func findOutcome(outcomes []train.Outcome, laneName string) (train.Outcome, bool) {
	for _, o := range outcomes {
		if o.Lane == laneName {
			return o, true
		}
	}
	return train.Outcome{}, false
}

// recoverLaneConflict replays laneName inside its isolated ResolverDir, resolves markers once, and re-enqueues.
func recoverLaneConflict(ctx context.Context, store *lane.Store, cfg train.Config, d *reviewLoop,
	laneName, tipOID string, ejected train.Outcome, out io.Writer,
) error {
	resDir := ejected.ResolverDir
	defer removeResolverWorktree(ctx, store.MainDir, resDir)
	baseOID := laneBaseOID(ctx, d.root, store.MainDir, tipOID)
	resolver := cmp.Or(d.o.ResolveAgent, d.fixer, agentid.Claude)
	targetHead, resolvedTip, err := replayLaneConflict(ctx, d.root, resDir, baseOID, tipOID, resolver)
	if err != nil {
		return fmt.Errorf("conflict recovery for %s: %w", laneName, err)
	}
	if err := recordLaneVerdict(ctx, store.MainDir, targetHead, resolvedTip, d); err != nil {
		return fmt.Errorf("re-stamp review verdict: %w", err)
	}
	removeResolverWorktree(ctx, store.MainDir, resDir)
	res, err := train.EnqueueAndRun(ctx, cfg, laneName, resolvedTip)
	if err != nil {
		return err
	}
	return handleLaneLandResult(ctx, store, cfg, d, laneName, resolvedTip, res, out, false)
}

// ResolveLaneConflict replays laneDir onto the resolver worktree and updates its tip without stamping a verdict.
func ResolveLaneConflict(ctx context.Context, mainDir, laneDir, tipOID, resolverAgent string,
	ejected train.Outcome,
) (string, error) {
	resDir := ejected.ResolverDir
	defer removeResolverWorktree(ctx, mainDir, resDir)
	baseOID := laneBaseOID(ctx, laneDir, mainDir, tipOID)
	_, resolvedTip, err := replayLaneConflict(ctx, laneDir, resDir, baseOID, tipOID, resolverAgent)
	if err != nil {
		return "", err
	}
	removeResolverWorktree(ctx, mainDir, resDir)
	return resolvedTip, nil
}

func replayLaneConflict(ctx context.Context, laneDir, resDir, baseOID, tipOID, resolver string) (string, string, error) {
	targetHead, err := gitx.New(resDir).RevParse(ctx, "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("conflict recovery head: %w", err)
	}
	resolvedTip, err := cherryPickAndResolve(ctx, resDir, baseOID, tipOID, resolver)
	if err != nil {
		return "", "", fmt.Errorf("conflict recovery: %w", err)
	}
	if err := syncResolvedLaneRef(ctx, laneDir, targetHead, resolvedTip); err != nil {
		return "", "", err
	}
	return targetHead, resolvedTip, nil
}

func cherryPickAndResolve(ctx context.Context, resDir, baseOID, tipOID, resolver string) (string, error) {
	g := gitx.New(resDir)
	commits, err := revListCommits(ctx, g, baseOID, tipOID)
	if err != nil || len(commits) == 0 {
		return "", cmp.Or(err, errors.New("no commits to replay"))
	}
	for _, sha := range commits {
		if err := cherryPickOne(ctx, g, resDir, sha, resolver); err != nil {
			_, _ = g.Write(ctx, "cherry-pick", "--abort")
			return "", err
		}
	}
	return g.RevParse(ctx, "HEAD")
}

func revListCommits(ctx context.Context, g *gitx.Runner, baseOID, tipOID string) ([]string, error) {
	out, err := g.Read(ctx, "rev-list", "--reverse", baseOID+".."+tipOID)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func cherryPickOne(ctx context.Context, g *gitx.Runner, resDir, sha, resolver string) error {
	if _, err := g.Write(ctx, "cherry-pick", sha); err == nil {
		return nil
	}
	files, err := unmergedFiles(ctx, g)
	if err != nil || len(files) == 0 {
		return cmp.Or(err, fmt.Errorf("cherry-pick %s failed without unmerged files", shortOID(sha)))
	}
	if err := laneConflictResolver(ctx, resDir, resolver, files); err != nil {
		return fmt.Errorf("resolve %s (%s): %w", shortOID(sha), strings.Join(files, ", "), err)
	}
	if err := verifyNoConflictMarkers(resDir, files); err != nil {
		return err
	}
	addArgs := append([]string{"add", "--"}, files...)
	if _, err := g.Write(ctx, addArgs...); err != nil {
		return err
	}
	if _, err := g.Write(ctx, "-c", "core.editor=true", "cherry-pick", "--continue"); err != nil {
		return err
	}
	return nil
}

func unmergedFiles(ctx context.Context, g *gitx.Runner) ([]string, error) {
	out, err := g.Read(ctx, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func verifyNoConflictMarkers(dir string, files []string) error {
	for _, rel := range files {
		if hasConflictMarker(filepath.Join(dir, rel)) {
			return fmt.Errorf("conflict markers remain in %s", rel)
		}
	}
	return nil
}

func hasConflictMarker(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, "=======") || strings.HasPrefix(line, ">>>>>>>") {
			return true
		}
	}
	if err := sc.Err(); err != nil {
		return false
	}
	return false
}

func syncResolvedLaneRef(ctx context.Context, laneDir, newBase, newTip string) error {
	g := gitx.New(laneDir)
	if _, err := g.Write(ctx, "reset", "--hard", newTip); err != nil {
		return fmt.Errorf("update lane worktree: %w", err)
	}
	_, _ = g.Write(ctx, "update-ref", refs.WorktreeBaseRef, newBase)
	return nil
}

func removeResolverWorktree(ctx context.Context, mainDir, resDir string) {
	if resDir == "" {
		return
	}
	_, _ = gitx.New(mainDir).Write(ctx, "worktree", "remove", "--force", resDir)
	_ = os.RemoveAll(resDir)
}

func runLaneConflictResolver(ctx context.Context, resDir, agentName string, files []string) error {
	if !agentid.IsSelectable(agentName) {
		agentName = agentid.Claude
	}
	prompt := fmt.Sprintf(
		"The isolated git worktree at %s has a cherry-pick conflict. Resolve every conflict marker in exactly these files, "+
			"and only these files: %s. Edit each file to its clean resolved content. Do NOT run git add, git commit, or any git command.",
		resDir, strings.Join(files, ", "),
	)
	_, err := ask.NewClient().Run(ctx, agent.RunOptions{
		Agent: agentName, Prompt: prompt, WorkDir: resDir, Tools: true, Fallback: route.FallbackAgents,
	}, nil)
	return err
}
