package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/review/loop"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// exitLaneConflict is the exit code for a lane land that hit a conflict or gate failure.
const exitLaneConflict = 3

// laneLandOpts carries the parsed `worktree land` flags into the merge train.
type laneLandOpts struct {
	Name, Target, Verify, ResolveAgent string
	Drain, NoClean, NoVerify, NewTests bool
}

func newLaneLandOpts(rest []string, drain bool, target, verify, resolveAgent string, noClean, noVerify, newTests bool) laneLandOpts {
	o := laneLandOpts{
		Target: target, Verify: verify, ResolveAgent: resolveAgent,
		Drain: drain, NoClean: noClean, NoVerify: noVerify, NewTests: newTests,
	}
	if !drain {
		o.Name = rest[0]
	}
	return o
}

func openLaneStore(repo *worktree.Repo) (*lane.Store, error) { return lane.OpenStore(repo.Main) }

// laneCreate provisions a lane through the adapter and prints its path.
func laneCreate(repo *worktree.Repo, name, branch string, owns []string) int {
	ctx := context.Background()
	out, err := adapter.HandleCreate(ctx, adapter.CreateInput{
		Name: name, Branch: branch, CWD: repo.Main, SessionID: "cli", Owns: owns,
	}, os.Stderr)
	if err != nil {
		return helptext.Fail("worktree create: %v", err)
	}
	if _, err := fmt.Println(out.Path); err != nil {
		return helptext.Fail("worktree create: created %s but could not print its path: %v", out.Path, err)
	}
	if store, err := openLaneStore(repo); err == nil {
		if metas, err := store.List(ctx); err == nil {
			printOverlaps(ctx, metas, out.Meta.Name)
		}
	}
	return 0
}

// printOverlaps writes the overlap advisory to stderr, only for pairs with lane `only` when it is set; never fails.
func printOverlaps(ctx context.Context, metas []lane.Meta, only string) {
	for _, o := range lane.Overlaps(ctx, metas) {
		if only == "" || o.A == only || o.B == only {
			fmt.Fprintln(os.Stderr, o)
		}
	}
}

// laneRow is one `worktree list` entry (JSON fields added, never renamed); nil live columns = unreadable, shown "?".
type laneRow struct {
	lane.Meta
	Active     *bool      `json:"active"`
	Agents     []string   `json:"agents,omitempty"`
	LastActive *time.Time `json:"last_active"`
	Ahead      *int       `json:"ahead"`
	Dirty      *bool      `json:"dirty"`
}

// laneRows reads each lane's live state; active lanes sort first, then newest activity.
func laneRows(ctx context.Context, store *lane.Store, metas []lane.Meta) []laneRow {
	dirs := make([]string, len(metas))
	for i, m := range metas {
		dirs[i] = m.Path
	}
	procs, scanErr := worktree.AgentsIn(dirs)
	main := gitx.New(store.MainDir)
	rows, _ := parallel.Map(ctx, metas, 4, func(ctx context.Context, m lane.Meta) (laneRow, error) {
		r := laneRow{Meta: m}
		for _, p := range procs[m.Path] {
			r.Agents = append(r.Agents, fmt.Sprintf("%s:%d", p.Comm, p.PID))
		}
		if scanErr == nil {
			active := len(r.Agents) > 0
			r.Active = &active
		}
		r.LastActive = laneLastActive(ctx, m)
		r.Ahead = laneAhead(ctx, main, m)
		if st, err := gitx.New(m.Path).StatusV2(ctx); err == nil {
			dirty := len(st) > 0
			r.Dirty = &dirty
		}
		return r, nil
	})
	slices.SortStableFunc(rows, compareLaneRows)
	return rows
}

// laneLastActive is the lane's newest activity; nil with no timestamp or one in the future.
func laneLastActive(ctx context.Context, m lane.Meta) *time.Time {
	set, ok := lane.PathSet(ctx, m)
	if !ok {
		return nil
	}
	if t := lane.LastActive(ctx, m, set); !t.IsZero() && !t.After(time.Now()) {
		return &t
	}
	return nil
}

// laneAhead counts the lane's commits beyond HEAD; nil when git could not read it.
func laneAhead(ctx context.Context, main *gitx.Runner, m lane.Meta) *int {
	out, err := main.Read(ctx, "rev-list", "--count", "HEAD..refs/heads/"+m.Branch)
	if err != nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return nil
	}
	return &n
}

// compareLaneRows orders active lanes first, then newest activity, unknown activity last.
func compareLaneRows(a, b laneRow) int {
	if aa, ba := isActive(a), isActive(b); aa != ba {
		if aa {
			return -1
		}
		return 1
	}
	switch {
	case a.LastActive == nil && b.LastActive == nil:
		return 0
	case a.LastActive == nil:
		return 1
	case b.LastActive == nil:
		return -1
	}
	return b.LastActive.Compare(*a.LastActive)
}

// laneList prints the lanes the store knows, as text or JSON; liveOnly keeps lanes with an active agent.
func laneList(repo *worktree.Repo, format string, liveOnly bool) int {
	ctx := context.Background()
	store, err := openLaneStore(repo)
	if err != nil {
		return helptext.Fail("worktree list: %v", err)
	}
	metas, err := store.List(ctx)
	if err != nil {
		return helptext.Fail("worktree list: %v", err)
	}
	rows := laneRows(ctx, store, metas)
	if liveOnly {
		rows = slices.DeleteFunc(rows, func(r laneRow) bool { return r.Active != nil && !*r.Active }) // unknown stays
	}
	if format == helptext.JSON {
		if rows == nil {
			rows = []laneRow{}
		}
		return helptext.WriteJSONOrFail("worktree list", rows)
	}
	if len(rows) == 0 {
		fmt.Println("no worktrees under", store.LanesRoot)
		return 0
	}
	printOverlaps(ctx, metas, "")
	for _, r := range rows {
		printLaneRow(r)
	}
	return 0
}

// printLaneRow prints one lane's text-format `worktree list` entry.
func printLaneRow(r laneRow) {
	live := "?"
	if r.Active != nil {
		live = "idle"
		if *r.Active {
			live = "live"
		}
	}
	age := "?"
	if r.LastActive != nil {
		age = ageShort(time.Since(*r.LastActive))
	}
	fmt.Printf("%-24s %-4s age=%-5s ahead=%s dirty=%s branch=%-20s base=%s port=%d\n  reopen:  cd %s\n",
		r.Name, live, age, knownOr(r.Ahead), knownOr(r.Dirty), r.Branch,
		oidSuffix(r.Base), r.Port,
		textutil.ShellQuote(r.Path))
}

// isActive reports a known live agent; an unknown scan counts as not active.
func isActive(r laneRow) bool { return r.Active != nil && *r.Active }

// knownOr prints a live column's value, or "?" when git could not read it.
func knownOr[T any](v *T) string {
	if v == nil {
		return "?"
	}
	return fmt.Sprint(*v)
}

// ageShort renders a duration as the largest whole unit: 5m, 3h, 2d.
func ageShort(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

// laneLandRun enqueues one lane (or drains the queue) through the speculative train.
func laneLandRun(ctx context.Context, repo *worktree.Repo, o laneLandOpts) int {
	store, err := openLaneStore(repo)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	cfg := train.Config{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetBranch: o.Target, NoClean: o.NoClean, NoVerify: o.NoVerify,
		CustomGate: o.Verify, SkipReviewCheck: !hasLaneReviewNotes(ctx, store.MainDir), Out: os.Stderr,
		AllowNewTests: o.NewTests,
	}
	var landed, ejected []train.Outcome
	var queuedOnly bool
	metas, _ := store.List(ctx) // read before land: a cleaning land removes each lane's meta
	if o.Drain {
		landed, ejected, queuedOnly, err = drainResolveLanes(ctx, store, cfg, o.ResolveAgent)
	} else {
		landed, ejected, queuedOnly, err = laneEnqueue(ctx, store, cfg, o.Name, o.ResolveAgent)
	}
	recordLaneTimes(ctx, store.MainDir, metas, landed)
	if !o.NoClean {
		deleteLandedBranches(ctx, store.MainDir, metas, landed)
	}
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	return printLandOutcomes(landed, ejected, queuedOnly)
}

// deleteLandedBranches deletes the branch of each landed lane whose directory is gone and whose tip is on HEAD (D1).
func deleteLandedBranches(ctx context.Context, mainDir string, metas []lane.Meta, landed []train.Outcome) {
	var branches []string
	for _, o := range landed {
		for _, m := range metas {
			if m.Name != o.Lane || m.Branch == "" {
				continue
			}
			if _, err := os.Stat(m.Path); errors.Is(err, os.ErrNotExist) {
				branches = append(branches, m.Branch)
			}
		}
	}
	for _, b := range adapter.DeleteLandedBranches(ctx, mainDir, branches) {
		fmt.Printf("deleted: branch %s (on HEAD)\n", b)
	}
}

// laneLandPreview replays the named lane (every lane when none is named) onto the target in memory; nothing changes.
func laneLandPreview(repo *worktree.Repo, names []string, target string) int {
	ctx := context.Background()
	store, err := openLaneStore(repo)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	g, cleanup, err := previewRunner(store)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	defer cleanup()
	head, err := previewTargetHead(ctx, g, target)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	metas, err := filterPreviewLanes(ctx, store, names)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	printOverlaps(ctx, metas, "")
	code := runLanePreviews(ctx, g, metas, head)
	if code < 0 {
		return 1
	}
	fmt.Println("preview only: each lane replayed onto the head as the train does; no gate or land test ran, nothing changed")
	return code
}

func previewTargetHead(ctx context.Context, g *gitx.Runner, target string) (string, error) {
	cur, err := g.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("primary checkout has no current branch: %w", err)
	}
	branch := strings.TrimSpace(string(cur))
	if t := strings.TrimPrefix(target, "refs/heads/"); t != "" && t != branch {
		return "", fmt.Errorf("--target %s does not match the current branch %s", target, branch)
	}
	head, err := g.RevParse(ctx, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("target %s: %w", branch, err)
	}
	return head, nil
}

func filterPreviewLanes(ctx context.Context, store *lane.Store, names []string) ([]lane.Meta, error) {
	metas, err := store.List(ctx)
	if err != nil || len(names) == 0 {
		return metas, err
	}
	var out []lane.Meta
	for _, m := range metas {
		if m.Name == names[0] || filepath.Base(m.Path) == names[0] {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no lane named %q", names[0])
	}
	return out, nil
}

func runLanePreviews(ctx context.Context, g *gitx.Runner, metas []lane.Meta, head string) int {
	code := 0
	for _, m := range metas {
		line, next, err := previewLane(ctx, g, m, head)
		if err != nil {
			return helptext.Fail("worktree land: %s: %v", m.Name, err) * -1
		}
		fmt.Println(line)
		if next == "" {
			code = exitLaneConflict
			continue
		}
		head = next
	}
	return code
}

// previewRunner is a git runner whose new objects go to a temp dir; cleanup removes it.
func previewRunner(store *lane.Store) (*gitx.Runner, func(), error) {
	tmp, err := os.MkdirTemp("", "claude-code-land-preview-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	// The repository's objects are alternates, listed in a file: the env form splits a path on ':'.
	alt := filepath.Join(store.CommonGitDir, "objects") + "\n"
	err = os.MkdirAll(filepath.Join(tmp, "info"), 0o700)
	if err == nil {
		err = os.WriteFile(filepath.Join(tmp, "info", "alternates"), []byte(alt), 0o600)
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	g := gitx.New(store.MainDir)
	g.Env = []string{"GIT_OBJECT_DIRECTORY=" + tmp}
	return g, cleanup, nil
}

// previewLane replays m's base..tip onto head as the train does; next is the replayed tip, "" on conflict.
func previewLane(ctx context.Context, g *gitx.Runner, m lane.Meta, head string) (line, next string, err error) {
	tip, err := gitx.New(m.Path).RevParse(ctx, "HEAD")
	if err != nil {
		return "", "", err
	}
	base := train.ReplayBase(ctx, g, m.Base, head, tip)
	n, err := g.Read(ctx, "rev-list", "--count", "--no-merges", base+".."+tip)
	if err != nil {
		return "", "", err
	}
	next, conflict, err := g.Replay(ctx, head, base, tip)
	if err != nil { // the train's own fallback when git replay is unavailable
		next, conflict, err = g.ReplayFallback(ctx, head, base, tip)
	}
	if err != nil {
		return "", "", err
	}
	if conflict {
		return fmt.Sprintf("conflict: %s%s: replay from base %s onto the head stops", m.Name, oidSuffix(tip), worktree.ShortOID(base)), "", nil
	}
	return fmt.Sprintf("replays clean: %s%s: %s commit(s)", m.Name, oidSuffix(tip), strings.TrimSpace(string(n))), next, nil
}

func hasLaneReviewNotes(ctx context.Context, dir string) bool {
	entries, err := refs.ListPrefix(ctx, dir, review.VerdictRefPrefix)
	return err == nil && len(entries) > 0
}

func laneEnqueue(ctx context.Context, store *lane.Store, cfg train.Config, name, resolver string,
) ([]train.Outcome, []train.Outcome, bool, error) {
	meta, tip, err := laneHead(ctx, store, name)
	if err != nil {
		return nil, nil, false, err
	}
	acceptFinal(ctx, cfg, meta.Path, tip)
	res, err := runLane(ctx, cfg, meta, tip, resolver)
	if err != nil {
		return res.Landed, res.Ejected, false, err
	}
	if !res.BecameLeader && len(res.Ejected) == 0 {
		if resolver != "" {
			fmt.Printf("queued: %s (leader pid %d lands it; rerun with --resolve-agent %s if ejected)\n",
				meta.Name, res.LeaderPID, resolver)
		} else {
			fmt.Printf("queued: %s (leader pid %d lands it)\n", meta.Name, res.LeaderPID)
		}
	}
	queuedOnly := !res.BecameLeader && len(res.Landed) == 0 && len(res.Ejected) == 0
	return res.Landed, res.Ejected, queuedOnly, nil
}

// recordLaneTimes appends each landed lane's create-to-land wall time to the direct-or-lane rows (owner, 2026-12-03).
func recordLaneTimes(ctx context.Context, mainDir string, metas []lane.Meta, landed []train.Outcome) {
	for _, o := range landed {
		i := slices.IndexFunc(metas, func(m lane.Meta) bool { return m.Name == o.Lane })
		if i < 0 || metas[i].CreatedAt.IsZero() {
			continue
		}
		files, _ := gitx.New(mainDir).DiffNames(ctx, metas[i].Base, o.TipOID)
		if err := lane.AppendRouteTime(lane.RouteLane, len(files), time.Since(metas[i].CreatedAt)); err != nil {
			fmt.Fprintf(os.Stderr, "worktree land: direct-or-lane time not recorded: %v\n", err)
		}
	}
}

// acceptFinal lets the session's own resolutions after a final round stand in for another review; the land test runs.
func acceptFinal(ctx context.Context, cfg train.Config, laneDir, tip string) {
	if cfg.NoVerify {
		return
	}
	n, err := loop.AcceptResolvedFinal(ctx, laneDir, cfg.MainDir, tip)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "worktree land: final-round resolutions not accepted: %v\n", err)
	case n > 0:
		fmt.Fprintf(os.Stderr, "review: %d final-round finding(s) resolved by the session; landing on the land test\n", n)
	}
}

func runLane(ctx context.Context, cfg train.Config, meta lane.Meta, tip, resolver string) (train.EnqueueResult, error) {
	if resolver == "" {
		return train.EnqueueAndRun(ctx, cfg, meta.Name, tip)
	}
	prev, found, err := train.ReadEjection(ctx, cfg.MainDir, meta.Name)
	if err != nil {
		return train.EnqueueResult{}, err
	}
	if found && canRecoverLane(ctx, cfg, prev, tip) {
		return retryLaneConflict(ctx, cfg, meta, resolver, train.EnqueueResult{BecameLeader: true, Ejected: []train.Outcome{prev}}, 0)
	}
	res, err := train.EnqueueAndRun(ctx, cfg, meta.Name, tip)
	if err != nil {
		return res, err
	}
	if res, err = observeLaneEjection(ctx, cfg.MainDir, meta.Name, tip, res); err != nil {
		return res, err
	}
	for i, e := range res.Ejected {
		if e.Lane == meta.Name && canRecoverLane(ctx, cfg, e, tip) {
			return retryLaneConflict(ctx, cfg, meta, resolver, res, i)
		}
	}
	return res, nil
}

// canRecoverLane checks that out has a resolver worktree matching tip and the requested target branch history.
func canRecoverLane(ctx context.Context, cfg train.Config, out train.Outcome, tip string) bool {
	if !loop.RecoverableEjection(out, tip) {
		return false
	}
	resHead, err := gitx.New(out.ResolverDir).RevParse(ctx, "HEAD")
	if err != nil || resHead == "" {
		return false
	}
	ok, err := gitx.New(cfg.MainDir).IsAncestor(ctx, resHead, "refs/heads/"+laneTargetBranch(ctx, cfg))
	return err == nil && ok
}

func observeLaneEjection(ctx context.Context, mainDir, name, tip string, res train.EnqueueResult,
) (train.EnqueueResult, error) {
	if res.BecameLeader {
		return res, nil
	}
	prev, found, err := train.ReadEjection(ctx, mainDir, name)
	if err == nil && found && prev.TipOID == tip {
		res.Ejected = append(res.Ejected, prev)
	}
	return res, err
}

func retryLaneConflict(ctx context.Context, cfg train.Config, meta lane.Meta, resolver string,
	res train.EnqueueResult, index int,
) (train.EnqueueResult, error) {
	e := res.Ejected[index]
	tip, err := loop.ResolveLaneConflict(ctx, cfg.MainDir, meta.Path, e.TipOID, resolver, e)
	if err != nil {
		res.Ejected[index].Reason = fmt.Sprintf("conflict resolution: %v", err)
		return res, nil
	}
	next, err := train.EnqueueAndRun(ctx, cfg, meta.Name, tip)
	if err != nil {
		return res, err
	}
	next.Landed = append(slices.Clone(res.Landed), next.Landed...)
	remaining := slices.DeleteFunc(slices.Clone(res.Ejected), func(other train.Outcome) bool {
		return other.Lane == e.Lane && other.TipOID == e.TipOID && other.Conflict
	})
	next.Ejected = append(remaining, next.Ejected...)
	return next, nil
}

// laneHead resolves lane metadata and its current HEAD commit.
func laneHead(ctx context.Context, store *lane.Store, name string) (lane.Meta, string, error) {
	metas, err := store.List(ctx)
	if err != nil {
		return lane.Meta{}, "", err
	}
	for _, m := range metas {
		if m.Name == name || filepath.Base(m.Path) == name {
			tip, err := gitx.New(m.Path).RevParse(ctx, "HEAD")
			return m, tip, err
		}
	}
	return lane.Meta{}, "", fmt.Errorf("no lane named %q", name)
}

func drainResolveLanes(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
) ([]train.Outcome, []train.Outcome, bool, error) {
	if resolver == "" {
		return drainLanes(ctx, cfg)
	}
	cfg.TargetBranch = laneTargetBranch(ctx, cfg)
	landed, ejected, queuedOnly, err := drainLanes(ctx, cfg)
	if err != nil {
		return landed, ejected, queuedOnly, err
	}
	remaining, requeued := requeueLaneConflicts(ctx, store, cfg, resolver, ejected)
	if !requeued {
		return landed, remaining, queuedOnly, nil
	}
	nextLanded, nextEjected, nextQueued, err := drainLanes(ctx, cfg)
	allLanded := append(landed, nextLanded...)
	allEjected := append(remaining, nextEjected...)
	return allLanded, allEjected, nextQueued && len(allLanded) == 0 && len(allEjected) == 0, err
}

func requeueLaneConflicts(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
	ejected []train.Outcome,
) ([]train.Outcome, bool) {
	var remaining []train.Outcome
	var requeued bool
	attempted := make(map[string]laneResolution)
	for _, e := range ejected {
		tried, err := attemptLaneResolution(ctx, store, cfg, resolver, e, attempted)
		if !tried {
			remaining = append(remaining, e)
			continue
		}
		if err != nil {
			e.Reason = fmt.Sprintf("conflict resolution: %v", err)
			remaining = append(remaining, e)
			continue
		}
		requeued = true
	}
	return remaining, requeued
}

type laneResolution struct {
	tip string
	err error
}

func attemptLaneResolution(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
	e train.Outcome, attempted map[string]laneResolution,
) (bool, error) {
	if !e.Conflict {
		return false, nil
	}
	if prev, tried := attempted[e.Lane]; tried {
		return prev.tip == e.TipOID, prev.err
	}
	if !loop.RecoverableEjection(e, e.TipOID) {
		return false, nil
	}
	err := requeueLaneConflict(ctx, store, cfg, resolver, e)
	attempted[e.Lane] = laneResolution{tip: e.TipOID, err: err}
	return true, err
}

func requeueLaneConflict(ctx context.Context, store *lane.Store, cfg train.Config, resolver string, e train.Outcome) error {
	meta, curTip, err := laneHead(ctx, store, e.Lane)
	if err != nil {
		return err
	}
	if curTip != e.TipOID {
		return fmt.Errorf("lane %s moved (%s != %s)", e.Lane, worktree.ShortOID(curTip), worktree.ShortOID(e.TipOID))
	}
	tip, err := loop.ResolveLaneConflict(ctx, cfg.MainDir, meta.Path, e.TipOID, resolver, e)
	if err != nil {
		return err
	}
	_, err = train.Enqueue(ctx, nil, cfg.MainDir, cfg.TargetBranch, e.Lane, tip)
	return err
}

// laneTargetBranch mirrors the train's default to the current branch, or main for a detached HEAD.
func laneTargetBranch(ctx context.Context, cfg train.Config) string {
	if target := strings.TrimSpace(cfg.TargetBranch); target != "" {
		return strings.TrimPrefix(target, "refs/heads/")
	}
	out, err := gitx.New(cfg.MainDir).Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if target := strings.TrimSpace(string(out)); err == nil && target != "" {
		return target
	}
	return "main"
}

// drainLanes runs the train under the non-blocking leader lock over queued refs until empty or stalled.
func drainLanes(ctx context.Context, cfg train.Config) ([]train.Outcome, []train.Outcome, bool, error) {
	res, err := train.Drain(ctx, cfg)
	if err != nil {
		return res.Landed, res.Ejected, false, err
	}
	if !res.BecameLeader {
		fmt.Printf("drain: another train leader is already active (pid %d)\n", res.LeaderPID)
		return nil, nil, true, nil
	}
	return res.Landed, res.Ejected, false, nil
}

// printLandOutcomes prints one line per lane; exit 0 when none was ejected, else 3.
func printLandOutcomes(landed, ejected []train.Outcome, queuedOnly bool) int {
	for _, o := range landed {
		fmt.Printf("landed:  %s%s\n", o.Lane, oidSuffix(o.AfterOID))
	}
	var shown *train.Timing
	for _, o := range landed {
		if o.Timing != nil && o.Timing != shown { // lanes landed by one pass share one Timing
			fmt.Println(o.Timing)
			shown = o.Timing
		}
	}
	for _, o := range ejected {
		kind := "ejected"
		switch {
		case o.Conflict:
			kind = "conflict"
		case o.GateFailed:
			kind = "gate failed"
		}
		fmt.Printf("%s: %s: %s\n", kind, o.Lane, o.Reason)
	}
	if len(ejected) > 0 {
		return exitLaneConflict
	}
	if len(landed) == 0 && !queuedOnly {
		fmt.Println("nothing landed; lanes stay queued")
	}
	return 0
}

// laneClean sweeps the named lane (or every lane when name is "") through the lane sweeper.
func laneClean(repo *worktree.Repo, name string, dryRun, force, apply, quick bool) int {
	ctx := context.Background()
	store, err := openLaneStore(repo)
	if err != nil {
		return helptext.Fail("worktree clean: %v", err)
	}
	opt := sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: "HEAD", Force: force, DeleteBranches: true, DryRun: dryRun || !apply,
		KeepFresh: quick, CallerPID: os.Getpid(), IsInUse: worktree.InUseBy,
	}
	if name != "" {
		opt.OnlyNames = []string{filepath.Base(name)}
	} else if quick {
		names, err := quickLaneNames(ctx, store)
		if err != nil {
			return helptext.Fail("worktree clean: list lanes: %v", err)
		}
		opt.OnlyNames = names
		if len(opt.OnlyNames) == 0 {
			return 0
		}
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	res, err := sweep.Sweep(ctx, rw, opt)
	if err != nil {
		return helptext.Fail("worktree clean: %v", err)
	}
	code := printLaneSweep(res, opt.DryRun, name != "")
	return max(code, rehomeOrphanedAfterClean(ctx, store, name, quick, opt.DryRun))
}

func rehomeOrphanedAfterClean(ctx context.Context, store *lane.Store, name string, quick, dryRun bool) int {
	if name != "" || quick {
		return 0
	}
	metas, err := store.List(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "worktree clean-all: list live lanes: %v\n", err)
		return 1
	}
	livePaths := make([]string, 0, len(metas))
	for _, m := range metas {
		if m.Path != "" {
			livePaths = append(livePaths, m.Path)
		}
	}
	n, err := lane.RehomeOrphanedSessions(paths.ConfigDir(), store.LanesRoot, store.MainDir, livePaths, dryRun)
	if n > 0 {
		if dryRun {
			fmt.Printf("orphaned sessions: %d eligible to re-home into main\n", n)
		} else {
			fmt.Printf("re-homed %d orphaned session(s) into main\n", n)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "worktree clean-all: re-home orphaned sessions: %v\n", err)
		return 1
	}
	return 0
}

func laneWorkspace(repo *worktree.Repo, open bool) int {
	ctx := context.Background()
	store, err := openLaneStore(repo)
	if err != nil {
		return helptext.Fail("worktree workspace: %v", err)
	}
	wsPath, _, err := store.SyncWorkspace(ctx)
	if err != nil {
		return helptext.Fail("worktree workspace: %v", err)
	}
	fmt.Println(wsPath)
	if !open {
		return 0
	}
	if err := openWorkspaceEditor(ctx, wsPath); err != nil {
		return helptext.Fail("worktree workspace --open: %v", err)
	}
	return 0
}

func openWorkspaceEditor(ctx context.Context, wsPath string) error {
	for _, bin := range []string{"code", "agy"} {
		if p, err := exec.LookPath(bin); err == nil {
			return exec.CommandContext(ctx, p, wsPath).Start()
		}
	}
	if runtime.GOOS == "darwin" {
		return exec.CommandContext(ctx, "open", wsPath).Start()
	}
	return errors.New("no editor found on PATH (tried code, agy)")
}

// quickLaneNames returns all launcher-made quick-* lane names in store.
func quickLaneNames(ctx context.Context, store *lane.Store) ([]string, error) {
	metas, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range metas {
		if strings.HasPrefix(m.Name, "quick-") {
			out = append(out, m.Name)
		}
	}
	return out, nil
}

func printLaneSweep(res sweep.SweepResult, dryRun, single bool) int {
	verb := "removed: "
	if dryRun {
		verb = "eligible:"
	}
	for _, r := range res.Removed {
		fmt.Printf("%s %s (%s)\n", verb, r.Path, r.Reason)
		if r.BranchDeleted {
			fmt.Printf("  branch deleted: %s\n", r.Branch)
		}
	}
	for _, k := range res.Kept {
		fmt.Printf("refused:  %s (%s)\n", k.Path, k.Reason)
	}
	for _, err := range res.Errors {
		fmt.Printf("error:    %v\n", err)
	}
	printLaneSweepSummary(len(res.Removed), len(res.Kept), dryRun, single)
	if len(res.Errors) > 0 || single && len(res.Removed) == 0 {
		return 1
	}
	return 0
}

func printLaneSweepSummary(removed, kept int, dryRun, single bool) {
	if single {
		return
	}
	if dryRun {
		fmt.Printf("%d eligible, %d refused — preview only, pass --yes to remove\n", removed, kept)
		return
	}
	fmt.Printf("removed %d, refused %d\n", removed, kept)
}
