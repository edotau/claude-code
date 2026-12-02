package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// exitV2Conflict is the exit code for a v2 land that hit a conflict or gate failure.
const exitV2Conflict = 3

// v2Land carries the parsed `worktree land` flags into the v2 train.
type v2Land struct {
	Name, Target, Verify           string
	Drain, NoClean, NoVerify, Slow bool
}

func newV2Land(rest []string, drain bool, target, verify string, noClean, noVerify, slow bool) v2Land {
	o := v2Land{Target: target, Verify: verify, Drain: drain, NoClean: noClean, NoVerify: noVerify, Slow: slow}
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
		fmt.Printf("%-24s branch=%-20s base=%s port=%d\n  reopen:  cd %s\n", m.Name, m.Branch, oidSuffix(m.Base), m.Port, m.Path)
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
		landed, ejected, queuedOnly, err = v2Drain(ctx, cfg)
	} else {
		landed, ejected, queuedOnly, err = v2Enqueue(ctx, store, cfg, o.Name)
	}
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	return printV2Outcomes(landed, ejected, queuedOnly)
}

func hasV2ReviewNotes(ctx context.Context, dir string) bool {
	oid, err := gitx.New(dir).RevParse(ctx, review.NotesRef)
	return err == nil && oid != ""
}

func v2Enqueue(ctx context.Context, store *lane.Store, cfg train.Config, name string) ([]train.Outcome, []train.Outcome, bool, error) {
	tip, err := v2LaneTip(ctx, store, name)
	if err != nil {
		return nil, nil, false, err
	}
	res, err := train.EnqueueAndRun(ctx, cfg, name, tip)
	if err != nil {
		return res.Landed, res.Ejected, false, err
	}
	if !res.BecameLeader {
		fmt.Printf("queued: %s (leader pid %d lands it)\n", name, res.LeaderPID)
		return nil, nil, true, nil
	}
	return res.Landed, res.Ejected, false, nil
}

// v2LaneTip resolves the HEAD commit of lane name from its worktree.
func v2LaneTip(ctx context.Context, store *lane.Store, name string) (string, error) {
	metas, err := store.List(ctx)
	if err != nil {
		return "", err
	}
	for _, m := range metas {
		if m.Name == name || filepath.Base(m.Path) == name {
			return gitx.New(m.Path).RevParse(ctx, "HEAD")
		}
	}
	return "", fmt.Errorf("no lane named %q", name)
}

// v2Drain runs the train under the non-blocking leader lock over queued refs until empty or stalled.
func v2Drain(ctx context.Context, cfg train.Config) ([]train.Outcome, []train.Outcome, bool, error) {
	target := v2TargetBranch(ctx, cfg)
	lockPath := filepath.Join(cfg.CommonGitDir, "lanes", "train-"+refs.TargetSlug(target)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, nil, false, err
	}
	var landed, ejected []train.Outcome
	ran, err := paths.TryFileLock(lockPath, 0, func() error {
		var derr error
		landed, ejected, derr = v2DrainLocked(ctx, cfg, target)
		return derr
	})
	if err != nil {
		return landed, ejected, false, err
	}
	if !ran {
		fmt.Println("drain: another train leader is already active")
		return nil, nil, true, nil
	}
	return landed, ejected, false, nil
}

func v2TargetBranch(ctx context.Context, cfg train.Config) string {
	if cfg.TargetBranch != "" {
		return cfg.TargetBranch
	}
	out, _ := gitx.New(cfg.MainDir).Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	return strings.TrimSpace(string(out))
}

func v2DrainLocked(ctx context.Context, cfg train.Config, target string) ([]train.Outcome, []train.Outcome, error) {
	tr, err := train.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tr.Close() }()
	var landed, ejected []train.Outcome
	for range 64 {
		queued, err := refs.ListPrefix(ctx, cfg.MainDir, refs.QueuePrefixFor(target))
		if err != nil || len(queued) == 0 {
			return landed, ejected, err
		}
		l, e, err := tr.RunOnce(ctx)
		landed, ejected = append(landed, l...), append(ejected, e...)
		if err != nil || len(l)+len(e) == 0 {
			return landed, ejected, err
		}
	}
	return landed, ejected, nil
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
func v2Clean(repo *worktree.Repo, name string, dryRun, force, apply bool) int {
	ctx := context.Background()
	store, err := openV2Store(repo)
	if err != nil {
		return helptext.Fail("worktree clean: %v", err)
	}
	opt := sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: "HEAD", Force: force, DeleteBranches: true, DryRun: dryRun || !apply,
		IsInUse: worktree.InUseBy,
	}
	if name != "" {
		opt.OnlyNames = []string{filepath.Base(name)}
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	res, err := sweep.Sweep(ctx, rw, opt)
	if err != nil {
		return helptext.Fail("worktree clean: %v", err)
	}
	return printV2Sweep(res, opt.DryRun, name != "")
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
	if len(res.Errors) > 0 || single && len(res.Removed) == 0 {
		return 1
	}
	return 0
}

// shadowSnap is the pre-land state the v1 land is compared against.
type shadowSnap struct {
	Base, TargetBefore, Tip string
}

// shadowBefore snapshots the lane and target before a v1 land; nil when shadow mode is off or unreadable.
func shadowBefore(ctx context.Context, repo *worktree.Repo, name string) *shadowSnap {
	if !adapter.ShadowEnabled() {
		return nil
	}
	store, err := openV2Store(repo)
	if err != nil {
		return nil
	}
	tip, err := v2LaneTip(ctx, store, name)
	if err != nil {
		return nil
	}
	g := gitx.New(store.MainDir)
	before, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return nil
	}
	out, err := g.Read(ctx, "merge-base", before, tip)
	if err != nil {
		return nil
	}
	return &shadowSnap{Base: strings.TrimSpace(string(out)), TargetBefore: before, Tip: tip}
}

// shadowAfter compares the v1 landed commit with the v2 in-memory replay; it never fails the land.
func shadowAfter(ctx context.Context, repo *worktree.Repo, snap *shadowSnap, landed string) {
	if snap == nil || landed == "" {
		return
	}
	r := train.ShadowCompare(ctx, repo.Main, snap.Base, snap.TargetBefore, snap.Tip, landed)
	if r.Err != nil && !errors.Is(r.Err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "[lanes-v2 shadow] error: %v\n", r.Err)
		return
	}
	fmt.Fprintf(os.Stderr, "[lanes-v2 shadow] match=%t v2=%s v1=%s (%s)\n", r.Match, r.V2TreeOID, r.V1TreeOID, r.Elapsed)
}
