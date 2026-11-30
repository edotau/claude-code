package worktree

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// QueueReady is the queue reason of a lane the hook judged finished and clean; only such lanes are drained.
const QueueReady = "finished and clean, ready to land"

// ErrDrainerBusy marks a second drainer for one checkout: it changes nothing and leaves its lanes queued.
var ErrDrainerBusy = errors.New("land drain: another drainer is running for this checkout")

// drainRunName keys the one drainer lease per checkout.
const drainRunName = "(land-drain)"

// DrainResult is one queued lane's outcome: landed, left queued (Left says why) or failed (Err).
type DrainResult struct {
	Lane   string
	Landed bool
	Batch  bool // landed through the one batch gate
	Left   string
	// Warning is a cleanup error after the lane landed and was dequeued.
	Warning string
	Err     error
}

// Line is the one-line result a drainer prints.
func (r DrainResult) Line() string {
	switch {
	case r.Err != nil:
		return fmt.Sprintf("drain %s: failed, left queued: %v", r.Lane, r.Err)
	case r.Landed && r.Warning != "":
		return fmt.Sprintf("drain %s: landed, warning: %s", r.Lane, r.Warning)
	case r.Landed && r.Batch:
		return fmt.Sprintf("drain %s: landed (batch gate)", r.Lane)
	case r.Landed:
		return fmt.Sprintf("drain %s: landed", r.Lane)
	}
	return fmt.Sprintf("drain %s: left queued: %s", r.Lane, r.Left)
}

// DrainQueue is the one drainer of a checkout: ready lanes batch under one gate, a failed gate falls back lane by lane.
func DrainQueue(ctx context.Context, repo *Repo, req LandRequest) (res []DrainResult, ht *HeadTestResult, err error) {
	lease := operationLeasePath(repo.Main, drainRunName)
	if err := os.MkdirAll(filepath.Dir(lease), 0o755); err != nil {
		return nil, nil, err
	}
	var read int64
	ran, err := paths.TryFileLock(lease, 0, func() error {
		_ = paths.AtomicWrite(lease+".who", []byte(strconv.Itoa(os.Getpid())+"\n"+cmp.Or(os.Getenv(LandWaitEnv), "manual drain")+"\n"), 0o600)
		res, ht, read = drainPasses(ctx, repo, req)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if !ran {
		pid, by := leaseHolder(lease + ".who")
		return nil, nil, fmt.Errorf("%w (pid %s, %s)", ErrDrainerBusy, pid, by)
	}
	staged := func(q QueuedLane) bool { return q.Reason == QueueStaged && q.QueuedAt >= read }
	if slices.ContainsFunc(QueuedReadOnly(repo.Main), staged) {
		EnsureDrainer(repo) // staged after the last pass read the queue; the lease is free now
	}
	return res, ht, nil
}

// drainPasses drains until a pass lands nothing; a later pass takes only lanes this drain has not handled yet.
func drainPasses(ctx context.Context, repo *Repo, req LandRequest) (all []DrainResult, ht *HeadTestResult, read int64) {
	handled := map[string]bool{}
	for {
		read = time.Now().Unix()
		res, h := drainAndTest(ctx, repo, req, handled)
		for _, r := range res {
			handled[r.Lane] = true
		}
		all, ht = append(all, res...), cmp.Or(h, ht)
		if ctx.Err() != nil || !slices.ContainsFunc(res, func(r DrainResult) bool { return r.Landed }) {
			return all, ht, read
		}
	}
}

// drainAndTest lands every ready lane as commits (no per-lane test), then runs the one head test over their union.
func drainAndTest(ctx context.Context, repo *Repo, req LandRequest, handled map[string]bool) ([]DrainResult, *HeadTestResult) {
	before := headOf(repo.Main)
	inner := req
	inner.NoHeadTest = true
	res := drain(ctx, repo, inner, handled)
	if req.NoVerify || req.FullVerify || req.Verify != "" || !slices.ContainsFunc(res, func(r DrainResult) bool { return r.Landed }) {
		return res, nil
	}
	return res, queueHeadTest(ctx, repo, req, AuditItem{Base: before, SHA: headOf(repo.Main)})
}

func readyLanes(repo *Repo, readOnly bool) (names []string) {
	queued := Queued
	if readOnly {
		queued = QueuedReadOnly
	}
	for _, q := range queued(repo.Main) {
		if q.Reason == QueueReady || q.Reason == QueueStaged {
			names = append(names, filepath.Base(q.Lane))
		}
	}
	return names
}

// DrainPlan is what DrainQueue would do, one line each; it changes nothing.
func DrainPlan(ctx context.Context, repo *Repo, req LandRequest) []string {
	names := readyLanes(repo, true)
	if len(names) == 0 {
		return []string{"drain: no ready lanes queued"}
	}
	gate, source, err := chooseVerifyGate(repo.Main, req.Verify, req.NoVerify)
	gateLine := "verify: skipped (--no-verify)"
	switch {
	case err != nil:
		gateLine = "verify: " + err.Error()
	case gate != "":
		gateLine = fmt.Sprintf("verify: %s (%s)", gate, source)
	}
	lines := []string{fmt.Sprintf("drain: dry run, %d ready lanes: %s", len(names), strings.Join(names, ", "))}
	var own []string
	for _, n := range names {
		if collector := CollectorForLane(repo, n); collector != "" {
			lines = append(lines, fmt.Sprintf("drain %s: would pick into %s; review and land the collector", n, collector))
		} else {
			own = append(own, n)
		}
	}
	if len(own) == 0 {
		return lines
	}
	if len(own) == 1 { // the real drain lands a single lane without the collapse check
		return append(lines, fmt.Sprintf("drain: would land %s alone", own[0]), gateLine, headTestLine)
	}
	var usable []string
	for _, n := range own {
		if _, err := collapseLanes(ctx, repo, CollapseRequest{Lanes: []string{n}, Keep: true}); err != nil {
			lines = append(lines, fmt.Sprintf("drain %s: would be left queued: %v", n, err))
		} else {
			usable = append(usable, n)
		}
	}
	if len(usable) > 0 {
		lines = append(lines, fmt.Sprintf("drain: would batch %s under one gate", strings.Join(usable, ", ")))
	}
	return append(lines, "drain: would review the batch once, then land it", gateLine, headTestLine)
}

const headTestLine = "head test: one queued go test over the changed + importing packages of every landed lane, after the commits"

func drain(ctx context.Context, repo *Repo, req LandRequest, handled map[string]bool) []DrainResult {
	names := slices.DeleteFunc(readyLanes(repo, false), func(n string) bool { return handled[n] })
	var res []DrainResult
	// Child lanes skip their own review; their collector reviews the combined patch once.
	for _, name := range slices.Clone(names) {
		collector := CollectorForLane(repo, name)
		if collector == "" {
			continue
		}
		names = slices.DeleteFunc(names, func(n string) bool { return n == name })
		err := Collapse(ctx, repo, CollapseRequest{Collector: collector, Lanes: []string{name}, Keep: req.NoClean, Out: req.Out})
		if err != nil {
			res = append(res, DrainResult{Lane: name, Err: err})
		} else {
			res = append(res, DrainResult{Lane: name, Left: "picked into " + collector + "; review and land the collector"})
		}
	}
	switch len(names) {
	case 0:
		return res
	case 1: // one try at the lease, as a batch does: a lane another land holds stays queued, never waited on
		holdLanes(repo, names, nil, &res, func(held []string) {
			if len(held) == 1 {
				res = append(res, landOne(ctx, repo, req, held[0], Land))
			}
		})
		return res
	}
	return append(res, landBatch(ctx, repo, req, names)...)
}

// landOne is one `worktree land <name>` through run; it neither prints nor exits.
func landOne(ctx context.Context, repo *Repo, req LandRequest, name string, run landFunc) DrainResult {
	landed := false
	req.Name, req.AfterLand = name, func(string) { landed = true }
	out, err := run(ctx, repo, req)
	switch {
	case err != nil && landed: // applied and dequeued; only the cleanup failed
		return DrainResult{Lane: name, Landed: true, Warning: err.Error()}
	case err != nil:
		return DrainResult{Lane: name, Err: err}
	case out.Blocked:
		return DrainResult{Lane: name, Left: "blocked by its plan (shown above)"}
	}
	return DrainResult{Lane: name, Landed: true}
}

type landFunc func(context.Context, *Repo, LandRequest) (*landOutcome, error)

// batchLand lands the collector; tests swap it.
var batchLand landFunc = landLeased

// landLeased lands req.Name under its lease, as `worktree land <name>` does.
func landLeased(ctx context.Context, repo *Repo, req LandRequest) (out *landOutcome, err error) {
	lerr := WithLandLease(ctx, repo, req.Name, req.Out, func(string) error {
		out, err = Land(ctx, repo, req)
		return nil
	})
	return out, cmp.Or(lerr, err)
}

// holdLanes takes each lane's worktree lease (one try); a busy lane gets a left-queued result and is skipped.
func holdLanes(repo *Repo, names, held []string, res *[]DrainResult, fn func(held []string)) {
	if len(names) == 0 {
		fn(held)
		return
	}
	ran := false
	err := withWorktreeLease(repo, names[0], func() error {
		ran = true
		holdLanes(repo, names[1:], append(held, names[0]), res, fn)
		return nil
	})
	if !ran {
		*res = append(*res, DrainResult{Lane: names[0], Left: cmp.Or(errText(err, ""), "lease not taken")})
		holdLanes(repo, names[1:], held, res, fn)
	}
}

// batchRun is one batch: the collector this run created (or a named collector) and each picked lane's head.
type batchRun struct {
	collector, dir, branch string
	named                  bool // user-named collector: never discarded or bypassed by lane-by-lane fallback
	heads                  map[string]string
	pickHead               string // the collector head after the picks
	lanes                  []collapseLane
	picked, conflicted     []string
	tried                  map[string]bool
	res                    []DrainResult
}

// newBatchRun initializes tracking for a temporary batch or an existing named collector.
func newBatchRun(collector, dir string) *batchRun {
	b := &batchRun{collector: collector, dir: dir, named: collector != "",
		heads: map[string]string{}, tried: map[string]bool{}}
	if dir != "" {
		b.branch, _ = currentWorktreeBranch(dir)
	}
	return b
}

// CollapseLand picks optional lanes into a named collector, reviews it once, and optionally lands it.
func CollapseLand(ctx context.Context, repo *Repo, creq CollapseRequest, lreq LandRequest) ([]DrainResult, error) {
	if lreq.Out == nil {
		lreq.Out = cmp.Or(creq.Out, io.Writer(os.Stdout))
	}
	if lreq.Err == nil {
		lreq.Err = os.Stderr
	}
	if creq.DryRun {
		return collapseLandDryRun(ctx, repo, creq)
	}
	dir, err := collapseCollector(repo, creq)
	if err != nil {
		return nil, err
	}
	b := newBatchRun(creq.Collector, dir)
	if len(creq.Lanes) > 0 {
		holdLanes(repo, creq.Lanes, nil, &b.res, func(held []string) {
			if len(held) > 0 {
				b.add(ctx, repo, lreq, held)
			}
		})
	}
	if len(creq.Lanes) > 0 && len(b.picked) == 0 {
		b.leaveConflicted()
		return b.res, fmt.Errorf("%w: no lanes picked into %s", ErrCollapseStopped, creq.Collector)
	}
	b.review(ctx, repo, lreq)
	if creq.Land {
		lreq.Stage = false
		b.landNamed(ctx, repo, lreq)
	}
	return b.res, collapseLandErr(b)
}

func collapseLandDryRun(ctx context.Context, repo *Repo, creq CollapseRequest) ([]DrainResult, error) {
	if len(creq.Lanes) > 0 {
		if _, err := CollapsePick(ctx, repo, creq); err != nil {
			return nil, err
		}
	}
	if creq.Review || creq.Land {
		fmt.Fprintf(creq.Out, "would review collector %s\n", creq.Collector)
	}
	if creq.Land {
		fmt.Fprintf(creq.Out, "would land collector %s\n", creq.Collector)
	}
	return nil, nil
}

// landNamed lands a user-named collector once without falling back to lane-by-lane lands.
func (b *batchRun) landNamed(ctx context.Context, repo *Repo, req LandRequest) {
	var head string
	breq := req
	breq.Name, breq.ReviewChecked, breq.AfterLand = b.collector, false, func(h string) { head = h }
	out, err := batchLand(ctx, repo, breq)
	if head != "" || (err == nil && !out.Blocked) {
		b.closeLanes(ctx, repo, req, head, err)
		b.resolveConflicted(ctx, repo, req)
		if len(b.lanes) == 0 {
			b.res = append(b.res, DrainResult{Lane: b.collector, Landed: true})
		}
		return
	}
	b.notLanded(ctx, repo, req, err)
}

func collapseLandErr(b *batchRun) error {
	for _, r := range b.res {
		if r.Err != nil {
			return r.Err
		}
		if r.Left != "" && strings.Contains(r.Left, "review is not clean") {
			return fmt.Errorf("%w: %s", errReviewNotClean, r.Left)
		}
	}
	return nil
}

// landBatch holds every source lane's lease, picks the lanes into one collector, gates and lands it once.
func landBatch(ctx context.Context, repo *Repo, req LandRequest, names []string) (res []DrainResult) {
	holdLanes(repo, names, nil, &res, func(held []string) {
		if len(held) > 0 {
			res = append(res, landHeldBatch(ctx, repo, req, held)...)
		}
	})
	return res
}

// review runs the batch's review loop before the land lock is taken, so it overlaps the holder's gate and tests.
func (b *batchRun) review(ctx context.Context, repo *Repo, req LandRequest) {
	if req.NoVerify || LaneReviewReader == nil {
		return
	}
	base, err := currentWorktreeBranch(repo.Main)
	if err != nil {
		return // the land's reviewGate runs the missing round instead
	}
	fmt.Fprintf(req.Out, "drain: reviewing batch %s against %s\n", b.collector, base)
	runLaneRound(ctx, b.dir, []string{"review", "loop", "--base", base})
}

func landHeldBatch(ctx context.Context, repo *Repo, req LandRequest, names []string) []DrainResult {
	b := newBatchRun("", "")
	b.add(ctx, repo, req, names)
	if len(b.picked) == 0 {
		b.leaveConflicted()
		return b.res
	}
	b.reviewWhileHeld(ctx, repo, req, func() { b.land(ctx, repo, req) })
	return b.res
}

// reviewWhileHeld reviews the batch, picks newly staged lanes while the land lock is held, then runs fn once free.
func (b *batchRun) reviewWhileHeld(ctx context.Context, repo *Repo, req LandRequest, fn func()) {
	b.review(ctx, repo, req)
	b.holdLoop(ctx, repo, req, fn)
}

// holdLoop waits for the land lock, picking newly staged lanes meanwhile; it re-reviews only when the batch grew.
func (b *batchRun) holdLoop(ctx context.Context, repo *Repo, req LandRequest, fn func()) {
	for {
		if _, busy := LandRunHolder(repo); !busy || ctx.Err() != nil {
			fn()
			return
		}
		more := slices.DeleteFunc(readyLanes(repo, false), func(n string) bool { return b.tried[n] })
		if len(more) > 0 {
			for _, n := range more {
				b.tried[n] = true // a busy lane is not retried every poll
			}
			holdLanes(repo, more, nil, &b.res, func(held []string) {
				before := len(b.picked)
				b.add(ctx, repo, req, held)
				if len(b.picked) > before {
					b.reviewWhileHeld(ctx, repo, req, fn)
					return
				}
				b.holdLoop(ctx, repo, req, fn)
			})
			return
		}
		sleepFn(pollInterval)
	}
}

// land gates and lands the batch once; a failed gate lands its lanes one by one.
func (b *batchRun) land(ctx context.Context, repo *Repo, req LandRequest) {
	var head string
	breq := req
	breq.Name, breq.NoClean, breq.ReviewChecked, breq.AfterLand = b.collector, false, false, func(h string) { head = h }
	fmt.Fprintf(req.Out, "drain: %d lanes in batch %s, one gate\n", len(b.picked), b.collector)
	out, err := batchLand(ctx, repo, breq)
	// head is set once the apply succeeded, so a later cleanup error leaves the work landed
	if head != "" || (err == nil && !out.Blocked) {
		b.closeLanes(ctx, repo, req, head, err)
		b.resolveConflicted(ctx, repo, req)
		return
	}
	b.notLanded(ctx, repo, req, err)
}

// notLanded settles a batch that did not land: an unclean review stays queued, a failed gate lands lane by lane.
func (b *batchRun) notLanded(ctx context.Context, repo *Repo, req LandRequest, err error) {
	b.leaveConflicted()
	if errors.Is(err, errReviewNotClean) {
		b.keepQueued(ctx, repo, req, err)
		return
	}
	if b.named {
		for _, n := range b.picked {
			b.res = append(b.res, DrainResult{Lane: n, Err: cmp.Or(err, errors.New("collector blocked by its plan"))})
		}
		if len(b.picked) == 0 {
			b.res = append(b.res, DrainResult{Lane: b.collector, Err: cmp.Or(err, errors.New("collector blocked by its plan"))})
		}
		return
	}
	b.discard(repo, req.Err)
	if err != nil && outcomeOf(err) == OutcomeGateFailed {
		fmt.Fprintf(req.Out, "drain: batch gate failed; landing the %d lanes one by one\n", len(b.picked))
		for _, n := range b.picked {
			b.res = append(b.res, landOne(ctx, repo, req, n, Land))
		}
		return
	}
	for _, n := range b.picked {
		b.res = append(b.res, DrainResult{Lane: n, Err: cmp.Or(err, errors.New("batch blocked by its plan (shown above)"))})
	}
}

// leaveConflicted keeps each conflicted lane queued with a result when the batch did not land.
func (b *batchRun) leaveConflicted() {
	for _, n := range b.conflicted {
		b.res = append(b.res, DrainResult{Lane: n, Left: "conflicted with the batch, which did not land; stays queued"})
	}
}

// keepQueued leaves a batch whose review is not clean queued as a collector; its lanes stay kept inside it.
func (b *batchRun) keepQueued(ctx context.Context, repo *Repo, req LandRequest, err error) {
	base, _ := currentWorktreeBranch(repo.Main)
	q := QueuedLane{Lane: b.dir, Repo: repo.Main, Branch: b.branch, Reason: "batch review not clean",
		Detail: errMsg(err), Next: reviewCmd(b.dir, base) + "; then claude-code worktree land " + b.collector}
	if qerr := EnqueueWithin(queueEditWait, q); qerr != nil {
		fmt.Fprintf(req.Err, "drain: warning: land queue: %v\n", qerr)
	}
	for _, n := range b.picked {
		in := QueuedLane{Lane: laneDirOf(ctx, repo, n), Repo: repo.Main, Reason: "in batch " + b.collector +
			" (review open)", Next: "lands with " + b.collector + "; then claude-code worktree clean " + n}
		_ = EnqueueWithin(queueEditWait, in)
		b.res = append(b.res, DrainResult{Lane: n, Left: "in batch " + b.collector + ", whose review is not clean"})
	}
}

// closeLanes closes each picked lane after the batch landed at head; err is a cleanup error after the apply.
func (b *batchRun) closeLanes(ctx context.Context, repo *Repo, req LandRequest, head string, err error) {
	for _, l := range b.lanes {
		r := closeBatchLane(ctx, repo, req, l, b, head)
		if r.Landed && err != nil && r.Warning == "" {
			r.Warning = fmt.Sprintf("batch %s cleanup: %v", b.collector, err)
		}
		b.res = append(b.res, r)
	}
	b.deleteBranch(repo, req.Err)
}

// resolveConflicted lands each conflicted lane alone; only drain still holds its source leases.
func (b *batchRun) resolveConflicted(ctx context.Context, repo *Repo, req LandRequest) {
	rreq := req
	rreq.ResolveAgent = cmp.Or(req.ResolveAgent, DefaultResolveAgent)
	run := Land
	if b.named {
		run = landLeased
	}
	for _, n := range b.conflicted {
		fmt.Fprintf(req.Out, "drain %s: conflicted with batch %s; landing it alone (--resolve-agent %s)\n",
			n, b.collector, rreq.ResolveAgent)
		b.res = append(b.res, landOne(ctx, repo, rreq, n, run))
	}
}

// add picks the usable lanes into the collector (created on the first pick); the rest get a left-queued result.
func (b *batchRun) add(ctx context.Context, repo *Repo, req LandRequest, names []string) {
	creq := CollapseRequest{Out: req.Out, Keep: true}
	var lanes []collapseLane
	for _, n := range names {
		b.tried[n] = true
		l, left := b.pinLane(ctx, repo, req, n, creq)
		if left != "" {
			b.res = append(b.res, DrainResult{Lane: n, Left: left})
			continue
		}
		lanes = append(lanes, l...)
	}
	if len(lanes) == 0 {
		return
	}
	o, err := b.pick(ctx, repo, creq, lanes)
	for _, l := range lanes {
		if slices.Contains(o.Picked, l.name) {
			b.lanes, b.picked = append(b.lanes, l), append(b.picked, l.name)
			continue
		}
		if slices.Contains(o.Conflicted, l.name) {
			b.conflicted = append(b.conflicted, l.name)
			continue
		}
		b.res = append(b.res, DrainResult{Lane: l.name, Left: cmp.Or(droppedWhy(o.Dropped, l.name), errText(err, "not picked"))})
	}
	if len(b.picked) == 0 && !b.named {
		b.discard(repo, req.Err)
		b.collector, b.dir, b.branch = "", "", ""
	}
}

// pick copies lanes into the collector, creating it when this run has none yet.
func (b *batchRun) pick(ctx context.Context, repo *Repo, creq CollapseRequest, lanes []collapseLane) (o PickOutcome, err error) {
	if b.collector == "" {
		if err = b.create(repo); err != nil {
			return o, err
		}
	}
	creq.Collector = b.collector
	if o, err = pickBatch(ctx, repo, b.dir, creq, lanes); err == nil {
		b.pickHead = headOf(b.dir)
	}
	return o, err
}

// pinLane resolves lane n for the batch with its head pinned; left is why it stays queued.
func (b *batchRun) pinLane(ctx context.Context, repo *Repo, req LandRequest, n string, creq CollapseRequest) (l []collapseLane, left string) {
	lreq := req
	lreq.Name = n
	if err := commitLaneDirt(ctx, repo, lreq, false); err != nil { // as a single land; the dry run never reaches here
		return nil, "uncommitted lane files not committed: " + err.Error()
	}
	dir := laneDirOf(ctx, repo, n)
	head := ""
	if dir != "" {
		head = headOf(dir)
	}
	creq.Lanes = []string{n}
	afterPin(dir)
	l, err := collapseLanes(ctx, repo, creq)
	if err != nil {
		return nil, err.Error()
	}
	for i := range l {
		l[i].pin = head // exactly the commit read above, never a later tip
	}
	b.heads[n] = head
	return l, ""
}

// afterPin is a test seam between reading a lane's head and its pick.
var afterPin = func(string) {}

// laneDirOf is the lane's worktree path, "" when it does not resolve.
func laneDirOf(ctx context.Context, repo *Repo, name string) string {
	dir, _ := resolveWorktree(ctx, repo, name)
	return dir
}

// collectorName is a fresh collector name: one-second time plus a random suffix; tests swap it.
var collectorName = func() string {
	return "land-batch-" + strconv.FormatInt(time.Now().Unix(), 36) + "-" + rand.Text()[:8]
}

// create makes a collector no one else has: `worktree add -b` fails on an existing branch, so that name is skipped.
func (b *batchRun) create(repo *Repo) error {
	for range 8 {
		name := collectorName()
		dest, err := resolveWorktreeBounded(repo, name)
		if err != nil {
			return err
		}
		branch, err := createBranchName(name, "")
		if err != nil {
			return err
		}
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		taken, err := addCollector(repo, name, dest, branch)
		if taken {
			continue
		}
		if err != nil {
			return err
		}
		b.collector, b.dir, b.branch = name, dest, branch
		return nil
	}
	return errors.New("no unused collector name after 8 tries")
}

// addCollector runs the exclusive `git worktree add -b`; taken reports the branch or directory already existed.
func addCollector(repo *Repo, name, dest, branch string) (taken bool, err error) {
	if err := os.MkdirAll(repo.Root, 0o755); err != nil {
		return false, err
	}
	baseRef := createBase(repo.Main, io.Discard)
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	base, baseErr := gitCmd(ctx, "-C", repo.Main, "rev-parse", "--verify", baseRef+"^{commit}").Output()
	if baseErr != nil {
		return false, fmt.Errorf("resolve %s: %w", baseRef, baseErr)
	}
	out, err := gitCmd(ctx, "-C", repo.Main, "worktree", "add", "--no-track", "-b", branch, dest, baseRef).CombinedOutput()
	if err != nil {
		if branchExists(repo.Main, branch) || paths.IsDir(dest) {
			return true, nil // another process holds the name; ours failed before creating anything it owns
		}
		return false, fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(string(out)))
	}
	seedWorktree(repo.Main, dest, io.Discard)
	sha := strings.TrimSpace(string(base))
	recordForkPoint(repo.Main, branch, base, nil, io.Discard)
	_ = openLedger(repo.Main, name, ledgerInfo{Path: dest, Branch: branch, Base: sha, BaseRef: baseRef, Session: "cli"})
	return false, nil
}

func errText(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}

// pickBatch cherry-picks lanes into the collector dir under its lease; a conflicting lane is dropped.
func pickBatch(ctx context.Context, repo *Repo, dir string, creq CollapseRequest, lanes []collapseLane) (o PickOutcome, err error) {
	if creq.DryRun {
		return collapsePicks(ctx, repo, dir, lanes, creq)
	}
	err = withWorktreeLease(repo, creq.Collector, func() error {
		if err := collapseReady(ctx, dir); err != nil {
			return fmt.Errorf("%w: collector %s: %v", ErrCollapseStopped, creq.Collector, err)
		}
		var perr error
		o, perr = collapsePicks(ctx, repo, dir, lanes, creq)
		return perr
	})
	return o, err
}

// droppedWhy is the reason in lane's "name (reason)" entry of dropped.
func droppedWhy(dropped []string, lane string) string {
	for _, d := range dropped {
		if why, ok := strings.CutPrefix(d, lane+" ("); ok {
			return "dropped from the batch: " + strings.TrimSuffix(why, ")")
		}
	}
	return ""
}

// closeBatchLane dequeues and removes a landed lane like afterLand, unless its head moved after it was copied.
func closeBatchLane(ctx context.Context, repo *Repo, req LandRequest, l collapseLane, b *batchRun, head string) DrainResult {
	if now := headOf(l.dir); now == "" || now != b.heads[l.name] {
		return DrainResult{Lane: l.name, Left: "lane moved after the batch was built; left queued"}
	}
	ctx = context.WithoutCancel(ctx) // the batch is applied: a cancel must not leave its lanes queued
	if path, err := laneContentIn(ctx, repo.Main, b.heads[l.name], cmp.Or(b.pickHead, head), ""); path != "" {
		why := ""
		if err != nil {
			why = ": " + err.Error()
		}
		return DrainResult{Lane: l.name, Left: "content not in the batch (" + path + ")" + why + "; left queued"}
	}
	r := DrainResult{Lane: l.name, Landed: true, Batch: true}
	if err := Dequeue(l.dir); err != nil {
		fmt.Fprintf(req.Err, "worktree land: warning: land queue: %v\n", err)
		r.Warning = fmt.Sprintf("land queue: %v", err)
	}
	if req.NoClean {
		return r
	}
	session := ledgerSession(l.dir)
	res, err := removeLanded(repo, l.name, l.dir, req.Err, LedgerClose{Via: "land", LandSHA: head, Head: head})
	if why := cmp.Or(errMsg(err), res.Reason); why != "" {
		r.Warning = strings.TrimPrefix(r.Warning+"; ", "; ") + fmt.Sprintf("landed in batch %s but lane kept: %s", b.collector, why)
	}
	if session != "" {
		text := fmt.Sprintf("lane %s landed in batch %s at %s", l.name, b.collector, ShortOID(head))
		if err := Append(session, Notice{TS: time.Now().Unix(), Kind: "lane-land", From: "drain", Text: text}); err != nil {
			fmt.Fprintf(req.Err, "worktree land: warning: notice: %v\n", err)
		}
	}
	return r
}

// errMsg is the message of err, "" for nil.
func errMsg(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// laneContentIn checks lane-changed paths against collectorHead; an empty base uses HEAD's merge-base.
func laneContentIn(ctx context.Context, main, laneHead, collectorHead, base string) (string, error) {
	if laneHead == "" || collectorHead == "" {
		return "(no head)", errors.New("lane or batch head unknown")
	}
	if base == "" {
		mb, err := runGit(ctx, main, nil, "merge-base", "HEAD", laneHead)
		if err != nil {
			return "(merge-base)", err
		}
		base = strings.TrimSpace(string(mb))
	}
	files, err := laneFiles(ctx, main, base, laneHead)
	if err != nil {
		return "(diff)", err
	}
	if len(files) == 0 {
		return "", nil
	}
	// one tree diff replaces two ls-tree calls per file: a file's entry differs iff the diff lists it
	differ, err := gitNames(ctx, main, "diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z", laneHead, collectorHead)
	if err != nil {
		return "(diff)", err
	}
	set := nameSet(differ)
	for _, f := range files {
		if set[f] {
			return f, nil
		}
	}
	return "", nil
}

// deleteBranch removes the collector branch this run created once its batch landed; a failure only warns.
func (b *batchRun) deleteBranch(repo *Repo, log io.Writer) {
	if b.branch == "" || b.named {
		return
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	if out, err := gitCmd(ctx, "-C", repo.Main, "branch", "-D", b.branch).CombinedOutput(); err != nil {
		fmt.Fprintf(log, "drain: warning: collector branch %s kept: %v: %s\n", b.branch, err, strings.TrimSpace(string(out)))
	}
}

// discard deletes the collector this run created, never by force when something other than its picks dirtied it.
func (b *batchRun) discard(repo *Repo, log io.Writer) {
	if b.collector == "" || b.named {
		return
	}
	left := func(why string) {
		fmt.Fprintf(log, "drain: collector %s left on disk (%s); inspect it, then worktree clean --force\n", b.collector, why)
	}
	if st, err := gitCmd(context.Background(), "-C", b.dir, "status", "--porcelain").Output(); err != nil || len(st) > 0 {
		left("it holds changes beyond the batch's picks")
		return
	}
	if cur, _ := currentWorktreeBranch(b.dir); cur != b.branch {
		left("its branch is not the one this run created")
		return
	}
	if res, err := CleanForce(repo, b.collector, false, nil); err != nil || res.Reason != "" {
		left(fmt.Sprintf("%v %s", err, res.Reason))
	}
}

// QueueStaged is the queue reason of a lane a land staged while the land lock was held; the drainer lands it.
const QueueStaged = "staged: the land lock was held; the drainer lands it"

// StagedNext is a staged entry's next step: nothing to type, the drainer is already on it.
const StagedNext = "none: the drainer lands it; claude-code worktree land --drain restarts it"

// DefaultResolveAgent settles a conflict the drainer or the lane-land worker meets when the caller named none.
const DefaultResolveAgent = "pi"

// LandRunHolder probes repo's land lock: busy names its holder; a free lock is taken and released at once.
func LandRunHolder(repo *Repo) (holder string, busy bool) {
	lease := operationLeasePath(repo.Main, landRunName)
	if os.MkdirAll(filepath.Dir(lease), 0o755) != nil {
		return "", false
	}
	if ran, err := paths.TryFileLock(lease, 0, func() error { return nil }); err != nil || ran {
		return "", false
	}
	pid, by := leaseHolder(lease + ".who")
	return "pid " + pid + ", " + by, true
}

// StagedFor is name's queue entry when that lane is staged for the drainer.
func StagedFor(ctx context.Context, repo *Repo, name string) (QueuedLane, bool) {
	dir, err := resolveWorktree(ctx, repo, name)
	if err != nil {
		return QueuedLane{}, false
	}
	q, ok := QueuedFor(repo.Main, dir)
	return q, ok && q.Reason == QueueStaged
}

// StageLane queues name for the drainer instead of waiting on holder; the caller starts it with EnsureDrainer.
func StageLane(ctx context.Context, repo *Repo, name, holder string) (string, error) {
	dir, err := resolveWorktree(ctx, repo, name)
	if err != nil {
		return "", err
	}
	branch, _ := currentWorktreeBranch(dir)
	q := QueuedLane{Lane: dir, Repo: repo.Main, Branch: branch, Reason: QueueStaged,
		Detail: "land lock held by " + holder, Next: StagedNext, QueuedAt: time.Now().Unix()}
	if err := EnqueueWithin(queueEditWait, q); err != nil {
		return "", err
	}
	return fmt.Sprintf("land %s: staged; the land lock is held (%s)", name, holder), nil
}

// drainSpawn starts a detached drainer in main; tests swap it so nothing spawns.
var drainSpawn = func(main string) bool {
	self, err := paths.SelfBinary()
	args := []string{"worktree", "land", "--drain", "--resolve-agent", DefaultResolveAgent}
	return err == nil && proc.SpawnDetached(self, args, main, nil)
}

// EnsureDrainer starts the drainer when a staged lane waits and no drainer holds the drain lease.
func EnsureDrainer(repo *Repo) bool {
	staged := func(q QueuedLane) bool { return q.Reason == QueueStaged }
	if !slices.ContainsFunc(QueuedReadOnly(repo.Main), staged) {
		return false
	}
	lease := operationLeasePath(repo.Main, drainRunName)
	if os.MkdirAll(filepath.Dir(lease), 0o755) != nil {
		return false
	}
	if ran, err := paths.TryFileLock(lease, 0, func() error { return nil }); err != nil || !ran {
		return false // the running drainer re-reads the queue before it exits (Phase 3.4)
	}
	return drainSpawn(repo.Main)
}
