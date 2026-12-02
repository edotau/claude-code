package cli

import (
	"context"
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
	"github.com/edotau/claude-code/internal/platform/textutil"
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
		landed, ejected, queuedOnly, err = v2Drain(ctx, cfg)
	} else {
		landed, ejected, queuedOnly, err = v2Enqueue(ctx, store, cfg, o.Name)
	}
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	return printV2Outcomes(landed, ejected, queuedOnly)
}

// v2LandPreview merges the named lane (every lane when none is named) onto the target in memory; nothing changes.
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
	cur, err := g.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return helptext.Fail("worktree land: primary checkout has no current branch: %v", err)
	}
	branch := strings.TrimSpace(string(cur))
	if t := strings.TrimPrefix(target, "refs/heads/"); t != "" && t != branch {
		return helptext.Fail("worktree land: --target %s does not match the current branch %s", target, branch)
	}
	head, err := g.RevParse(ctx, "refs/heads/"+branch)
	if err != nil {
		return helptext.Fail("worktree land: target %s: %v", branch, err)
	}
	metas, err := store.List(ctx)
	if err != nil {
		return helptext.Fail("worktree land: %v", err)
	}
	code, seen := 0, 0
	for _, m := range metas {
		if len(names) > 0 && m.Name != names[0] && filepath.Base(m.Path) != names[0] {
			continue
		}
		seen++
		line, next, err := previewLane(ctx, g, m, head)
		if err != nil {
			return helptext.Fail("worktree land: %s: %v", m.Name, err)
		}
		fmt.Println(line)
		if next == "" {
			code = exitV2Conflict
			continue
		}
		head = next
	}
	if len(names) > 0 && seen == 0 {
		return helptext.Fail("worktree land: no lane named %q", names[0])
	}
	fmt.Println("preview only: no gate or land test ran, nothing changed")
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

// previewLane reports how m's tip would merge onto head: commit count, or the conflicting paths.
// next is a simulated merge commit on a clean merge (the head for the following lane), "" on conflict.
func previewLane(ctx context.Context, g *gitx.Runner, m lane.Meta, head string) (line, next string, err error) {
	tip, err := gitx.New(m.Path).RevParse(ctx, "HEAD")
	if err != nil {
		return "", "", err
	}
	base, err := g.MergeBase(ctx, head, tip)
	if err != nil {
		return "", "", err
	}
	n, err := g.Read(ctx, "rev-list", "--count", head+".."+tip)
	if err != nil {
		return "", "", err
	}
	res, err := g.MergeTree(ctx, base, head, tip)
	if err != nil {
		return "", "", err
	}
	if !res.Clean {
		return fmt.Sprintf("conflict: %s%s: %s", m.Name, oidSuffix(tip), strings.Join(res.Conflicts, ", ")), "", nil
	}
	out, err := g.Write(ctx, "-c", "user.name=preview", "-c", "user.email=preview@localhost",
		"commit-tree", res.TreeOID, "-p", head, "-p", tip, "-m", "preview")
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("would land: %s%s: %s commit(s), merges clean", m.Name, oidSuffix(tip), strings.TrimSpace(string(n))), strings.TrimSpace(string(out)), nil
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
func v2Clean(repo *worktree.Repo, name string, dryRun, force, apply bool) int {
	ctx := context.Background()
	store, err := openV2Store(repo)
	if err != nil {
		return helptext.Fail("worktree clean: %v", err)
	}
	opt := sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: "HEAD", Force: force, DeleteBranches: true, DryRun: dryRun || !apply,
		CallerPID: os.Getpid(), IsInUse: worktree.InUseBy,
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
	if !single {
		if dryRun {
			fmt.Printf("%d eligible, %d refused — preview only, pass --yes to remove\n", len(res.Removed), len(res.Kept))
		} else {
			fmt.Printf("removed %d, refused %d\n", len(res.Removed), len(res.Kept))
		}
	}
	if len(res.Errors) > 0 || single && len(res.Removed) == 0 {
		return 1
	}
	return 0
}
