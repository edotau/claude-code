package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// exitV2Conflict is the exit code for a v2 land that hit a conflict or gate failure.
const exitV2Conflict = 3

// v2Land carries the parsed `worktree land` flags into the v2 train.
type v2Land struct {
	Name, Target, Verify, ResolveAgent string
	Drain, NoClean, NoVerify, Slow     bool
}

func newV2Land(rest []string, drain bool, target, verify, resolveAgent string, noClean, noVerify, slow bool) v2Land {
	o := v2Land{
		Target: target, Verify: verify, ResolveAgent: resolveAgent,
		Drain: drain, NoClean: noClean, NoVerify: noVerify, Slow: slow,
	}
	if !drain {
		o.Name = rest[0]
	}
	return o
}

func openV2Store(repo *worktree.Repo) (*lane.Store, error) { return lane.OpenStore(repo.Main) }

// v2Create provisions a lane through the adapter and prints its path.
func v2Create(repo *worktree.Repo, name, branch string) int {
	out, err := adapter.HandleCreate(context.Background(), adapter.CreateInput{
		Name: name, Branch: branch, CWD: repo.Main, SessionID: "cli",
	}, os.Stderr)
	if err != nil {
		return helptext.Fail("worktree create: %v", err)
	}
	if _, err := fmt.Println(out.Path); err != nil {
		return helptext.Fail("worktree create: created %s but could not print its path: %v", out.Path, err)
	}
	return 0
}

// v2List prints the lanes the v2 store knows, as text or JSON.
func v2List(repo *worktree.Repo, format string) int {
	store, err := openV2Store(repo)
	if err != nil {
		return helptext.Fail("worktree list: %v", err)
	}
	metas, err := store.List(context.Background())
	if err != nil {
		return helptext.Fail("worktree list: %v", err)
	}
	if format == helptext.JSON {
		if metas == nil {
			metas = []lane.Meta{}
		}
		return helptext.WriteJSONOrFail("worktree list", metas)
	}
	if len(metas) == 0 {
		fmt.Println("no worktrees under", store.LanesRoot)
		return 0
	}
	for _, m := range metas {
		fmt.Printf("%-24s branch=%-20s base=%s port=%d\n  reopen:  cd %s\n", m.Name, m.Branch, oidSuffix(m.Base), m.Port, textutil.ShellQuote(m.Path))
	}
	return 0
}

// v2LandRun enqueues one lane (or drains the queue) through the speculative train.
func v2LandRun(ctx context.Context, repo *worktree.Repo, o v2Land) int {
	store, err := openV2Store(repo)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	cfg := train.Config{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetBranch: o.Target, AllowSlowTests: o.Slow, NoClean: o.NoClean, NoVerify: o.NoVerify,
		CustomGate: o.Verify, SkipReviewCheck: !hasV2ReviewNotes(ctx, store.MainDir), Out: os.Stderr,
	}
	var landed, ejected []train.Outcome
	var queuedOnly bool
	if o.Drain {
		landed, ejected, queuedOnly, err = v2DrainResolve(ctx, store, cfg, o.ResolveAgent)
	} else {
		landed, ejected, queuedOnly, err = v2Enqueue(ctx, store, cfg, o.Name, o.ResolveAgent)
	}
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	return printV2Outcomes(landed, ejected, queuedOnly)
}

// v2LandPreview replays the named lane (every lane when none is named) onto the target in memory; nothing changes.
func v2LandPreview(repo *worktree.Repo, names []string, target string) int {
	ctx := context.Background()
	store, err := openV2Store(repo)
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
			code = exitV2Conflict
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

func hasV2ReviewNotes(ctx context.Context, dir string) bool {
	if entries, err := refs.ListPrefix(ctx, dir, review.VerdictRefPrefix); err == nil && len(entries) > 0 {
		return true
	}
	oid, err := gitx.New(dir).RevParse(ctx, review.NotesRef)
	return err == nil && oid != ""
}

func v2Enqueue(ctx context.Context, store *lane.Store, cfg train.Config, name, resolver string,
) ([]train.Outcome, []train.Outcome, bool, error) {
	meta, tip, err := v2LaneHead(ctx, store, name)
	if err != nil {
		return nil, nil, false, err
	}
	res, err := v2RunLane(ctx, cfg, meta, tip, resolver)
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

func v2RunLane(ctx context.Context, cfg train.Config, meta lane.Meta, tip, resolver string) (train.EnqueueResult, error) {
	if resolver == "" {
		return train.EnqueueAndRun(ctx, cfg, meta.Name, tip)
	}
	prev, found, err := train.ReadEjection(ctx, cfg.MainDir, meta.Name)
	if err != nil {
		return train.EnqueueResult{}, err
	}
	if found && v2CanRecover(ctx, cfg, prev, tip) {
		return v2RetryConflict(ctx, cfg, meta, resolver, train.EnqueueResult{BecameLeader: true, Ejected: []train.Outcome{prev}}, 0)
	}
	res, err := train.EnqueueAndRun(ctx, cfg, meta.Name, tip)
	if err != nil {
		return res, err
	}
	if res, err = v2ObserveEjection(ctx, cfg.MainDir, meta.Name, tip, res); err != nil {
		return res, err
	}
	for i, e := range res.Ejected {
		if e.Lane == meta.Name && v2CanRecover(ctx, cfg, e, tip) {
			return v2RetryConflict(ctx, cfg, meta, resolver, res, i)
		}
	}
	return res, nil
}

// v2CanRecover checks that out has a resolver worktree matching tip and the requested target branch history.
func v2CanRecover(ctx context.Context, cfg train.Config, out train.Outcome, tip string) bool {
	if !ask.RecoverableV2Ejection(out, tip) {
		return false
	}
	resHead, err := gitx.New(out.ResolverDir).RevParse(ctx, "HEAD")
	if err != nil || resHead == "" {
		return false
	}
	ok, err := gitx.New(cfg.MainDir).IsAncestor(ctx, resHead, "refs/heads/"+v2TargetBranch(ctx, cfg))
	return err == nil && ok
}

func v2ObserveEjection(ctx context.Context, mainDir, name, tip string, res train.EnqueueResult,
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

func v2RetryConflict(ctx context.Context, cfg train.Config, meta lane.Meta, resolver string,
	res train.EnqueueResult, index int,
) (train.EnqueueResult, error) {
	e := res.Ejected[index]
	tip, err := ask.ResolveLaneConflict(ctx, cfg.MainDir, meta.Path, e.TipOID, resolver, e)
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

// v2LaneHead resolves lane metadata and its current HEAD commit.
func v2LaneHead(ctx context.Context, store *lane.Store, name string) (lane.Meta, string, error) {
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

func v2DrainResolve(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
) ([]train.Outcome, []train.Outcome, bool, error) {
	if resolver == "" {
		return v2Drain(ctx, cfg)
	}
	cfg.TargetBranch = v2TargetBranch(ctx, cfg)
	landed, ejected, queuedOnly, err := v2Drain(ctx, cfg)
	if err != nil {
		return landed, ejected, queuedOnly, err
	}
	remaining, requeued := v2RequeueConflicts(ctx, store, cfg, resolver, ejected)
	if !requeued {
		return landed, remaining, queuedOnly, nil
	}
	nextLanded, nextEjected, nextQueued, err := v2Drain(ctx, cfg)
	allLanded := append(landed, nextLanded...)
	allEjected := append(remaining, nextEjected...)
	return allLanded, allEjected, nextQueued && len(allLanded) == 0 && len(allEjected) == 0, err
}

func v2RequeueConflicts(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
	ejected []train.Outcome,
) ([]train.Outcome, bool) {
	var remaining []train.Outcome
	var requeued bool
	attempted := make(map[string]v2Resolution)
	for _, e := range ejected {
		tried, err := v2AttemptResolution(ctx, store, cfg, resolver, e, attempted)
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

type v2Resolution struct {
	tip string
	err error
}

func v2AttemptResolution(ctx context.Context, store *lane.Store, cfg train.Config, resolver string,
	e train.Outcome, attempted map[string]v2Resolution,
) (bool, error) {
	if !e.Conflict {
		return false, nil
	}
	if prev, tried := attempted[e.Lane]; tried {
		return prev.tip == e.TipOID, prev.err
	}
	if !ask.RecoverableV2Ejection(e, e.TipOID) {
		return false, nil
	}
	err := v2RequeueConflict(ctx, store, cfg, resolver, e)
	attempted[e.Lane] = v2Resolution{tip: e.TipOID, err: err}
	return true, err
}

func v2RequeueConflict(ctx context.Context, store *lane.Store, cfg train.Config, resolver string, e train.Outcome) error {
	meta, curTip, err := v2LaneHead(ctx, store, e.Lane)
	if err != nil {
		return err
	}
	if curTip != e.TipOID {
		return fmt.Errorf("lane %s moved (%s != %s)", e.Lane, worktree.ShortOID(curTip), worktree.ShortOID(e.TipOID))
	}
	tip, err := ask.ResolveLaneConflict(ctx, cfg.MainDir, meta.Path, e.TipOID, resolver, e)
	if err != nil {
		return err
	}
	_, err = train.Enqueue(ctx, nil, cfg.MainDir, cfg.TargetBranch, e.Lane, tip)
	return err
}

// v2TargetBranch mirrors the train's default to the current branch, or main for a detached HEAD.
func v2TargetBranch(ctx context.Context, cfg train.Config) string {
	if target := strings.TrimSpace(cfg.TargetBranch); target != "" {
		return strings.TrimPrefix(target, "refs/heads/")
	}
	out, err := gitx.New(cfg.MainDir).Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if target := strings.TrimSpace(string(out)); err == nil && target != "" {
		return target
	}
	return "main"
}

// v2Drain runs the train under the non-blocking leader lock over queued refs until empty or stalled.
func v2Drain(ctx context.Context, cfg train.Config) ([]train.Outcome, []train.Outcome, bool, error) {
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

// printV2Outcomes prints one line per lane; exit 0 when none was ejected, else 3.
func printV2Outcomes(landed, ejected []train.Outcome, queuedOnly bool) int {
	for _, o := range landed {
		fmt.Printf("landed:  %s%s\n", o.Lane, oidSuffix(o.AfterOID))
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
		return exitV2Conflict
	}
	if len(landed) == 0 && !queuedOnly {
		fmt.Println("nothing landed; lanes stay queued")
	}
	return 0
}

// v2Clean sweeps the named lane (or every lane when name is "") through the v2 sweeper.
func v2Clean(repo *worktree.Repo, name string, dryRun, force, apply, quick bool) int {
	ctx := context.Background()
	store, err := openV2Store(repo)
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
	return printV2Sweep(res, opt.DryRun, name != "")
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

func printV2Sweep(res sweep.SweepResult, dryRun, single bool) int {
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
	printV2SweepSummary(len(res.Removed), len(res.Kept), dryRun, single)
	if len(res.Errors) > 0 || single && len(res.Removed) == 0 {
		return 1
	}
	return 0
}

func printV2SweepSummary(removed, kept int, dryRun, single bool) {
	if single {
		return
	}
	if dryRun {
		fmt.Printf("%d eligible, %d refused — preview only, pass --yes to remove\n", removed, kept)
		return
	}
	fmt.Printf("removed %d, refused %d\n", removed, kept)
}
