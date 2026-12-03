package sweep

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// SweepOptions configures one sweep; KeepFresh keeps a lane whose HEAD still equals its lane base ref.
type SweepOptions struct {
	MainDir, LanesRoot, CommonGitDir, TargetRef string
	Force, DeleteBranches, DryRun, KeepFresh    bool
	CallerPID                                   int
	OnlyNames                                   []string
	IsInUse                                     func(path string) (string, error)
}

// RemovedItem describes a removed worktree.
type RemovedItem struct {
	Path, Branch  string
	BranchDeleted bool
	Reason        string
}

// KeptItem describes a worktree left in place.
type KeptItem struct{ Path, Branch, Reason string }

// SweepResult summarizes a sweep.
type SweepResult struct {
	Removed  []RemovedItem
	Kept     []KeptItem
	Unlocked []string
	Errors   []error
}

// trashed pairs a verdict with where its directory was moved.
type trashed struct {
	V     verdict
	Trash string
}

// Sweep removes landed or forced lane worktrees and releases stale managed locks.
func Sweep(ctx context.Context, rw *refs.Writer, opt SweepOptions) (SweepResult, error) {
	var res SweepResult
	main := gitx.New(opt.MainDir)
	cands, err := listCandidates(ctx, main, opt)
	if err != nil || len(cands) == 0 {
		return res, err
	}
	main.Env = append(main.Env, "GIT_OPTIONAL_LOCKS=0")
	vs, err := parallel.Map(ctx, cands, 8, func(ctx context.Context, c Candidate) (verdict, error) {
		return inspect(ctx, main, opt, c), nil
	})
	if err != nil {
		return res, err
	}
	var ok []verdict
	for _, v := range vs {
		classify(&res, v, &ok)
	}
	if opt.DryRun {
		for _, v := range ok {
			if v.NeedUnlock {
				res.Unlocked = append(res.Unlocked, v.Cand.Path)
			}
			res.Removed = append(res.Removed, removedItem(v))
		}
		return res, nil
	}
	moved := trashAll(ctx, opt, ok, &res)
	finish(ctx, rw, opt, moved, &res)
	return res, nil
}

func classify(res *SweepResult, v verdict, ok *[]verdict) {
	if v.Err != nil {
		res.Errors = append(res.Errors, fmt.Errorf("%s: %w", v.Cand.Path, v.Err))
	}
	if v.Keep != "" {
		res.Kept = append(res.Kept, KeptItem{v.Cand.Path, v.Cand.Branch, v.Keep})
		return
	}
	*ok = append(*ok, v)
}

func removedItem(v verdict) RemovedItem {
	reason := "forced"
	if v.Safe.Safe {
		reason = "landed: " + v.Safe.Method
	}
	return RemovedItem{Path: v.Cand.Path, Branch: v.Cand.Branch, Reason: reason}
}

func hookEnv(opt SweepOptions, c Candidate) hook.Env {
	return hook.Env{Name: filepath.Base(c.Path), Path: c.Path, Branch: c.Branch,
		Target: opt.TargetRef, Commit: c.HeadOID, Root: opt.MainDir}
}

// recheckLock refreshes c's git worktree lock state so a replacement live or user lock is never unlocked.
func recheckLock(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate) (string, bool, error) {
	entries, err := main.WorktreeList(ctx)
	if err != nil {
		return "lock check failed", false, err
	}
	want := realPath(c.Path)
	for _, e := range entries {
		if realPath(e.Path) != want {
			continue
		}
		if e.Locked != c.Locked || e.LockReason != c.LockReason {
			return "lock changed", false, nil
		}
		keep, needUnlock := checkLock(opt, Candidate{Path: e.Path, Locked: e.Locked, LockReason: e.LockReason})
		return keep, needUnlock, nil
	}
	return "worktree vanished", false, nil
}

// recheck re-validates a lane after its pre-remove hook, which can run long enough for a session to resume it.
func recheck(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate) (string, bool, error) {
	if keep, err := inUse(opt, c.Path); keep != "" {
		return keep, false, err
	}
	keep, needUnlock, err := recheckLock(ctx, main, opt, c)
	if keep != "" {
		return keep, false, err
	}
	if opt.Force {
		return "", needUnlock, nil
	}
	g := gitx.New(c.Path)
	g.Env = append(g.Env, "GIT_OPTIONAL_LOCKS=0")
	st, err := g.StatusV2(ctx)
	if err != nil {
		return "status failed", false, err
	}
	if len(st) > 0 {
		return "dirty", false, nil
	}
	head, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return "head check failed", false, err
	}
	if head != c.HeadOID {
		return "head moved", false, nil
	}
	return "", needUnlock, nil
}

// trashOne runs the pre-remove hook, re-checks the lane and renames it into trash; a keep reason means untouched.
func trashOne(ctx context.Context, main *gitx.Runner, opt SweepOptions, trash string, c Candidate) (string, string, bool, error) {
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	r := hook.Run(hctx, c.Path, opt.MainDir, opt.CommonGitDir, hook.PreRemove, hookEnv(opt, c), nil)
	cancel()
	if r.Err != nil {
		fmt.Fprintf(os.Stderr, "warning: pre-remove hook failed for %s: %v\n", c.Path, r.Err)
	}
	keep, needUnlock, err := recheck(ctx, main, opt, c)
	if keep != "" {
		return "", keep, false, err
	}
	dst := filepath.Join(trash, fmt.Sprintf("%s-%d", filepath.Base(c.Path), time.Now().UnixNano()))
	err = os.MkdirAll(trash, 0o755)
	if err == nil {
		err = os.Rename(c.Path, dst)
	}
	if err != nil {
		return "", "rename failed", false, err
	}
	return dst, "", needUnlock, nil
}

// trashAll moves each worktree into .trash, deepest first, unlocking only after its rename succeeds.
func trashAll(ctx context.Context, opt SweepOptions, ok []verdict, res *SweepResult) []trashed {
	trash := filepath.Join(opt.LanesRoot, trashDir)
	main := gitx.New(opt.MainDir)
	var moved []trashed
	for _, v := range ok {
		dst, keep, needUnlock, err := trashOne(ctx, main, opt, trash, v.Cand)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Errorf("%s: %w", v.Cand.Path, err))
		}
		if keep != "" {
			res.Kept = append(res.Kept, KeptItem{v.Cand.Path, v.Cand.Branch, keep})
			continue
		}
		if needUnlock {
			// Unlock by the old path before finish prunes: prune skips locked worktrees.
			if _, err := main.Write(ctx, "worktree", "unlock", v.Cand.Path); err != nil {
				res.Errors = append(res.Errors, fmt.Errorf("unlock %s: %w", v.Cand.Path, err))
				if rerr := os.Rename(dst, v.Cand.Path); rerr != nil {
					res.Errors = append(res.Errors, fmt.Errorf("rollback %s: %w", v.Cand.Path, rerr))
				}
				res.Kept = append(res.Kept, KeptItem{v.Cand.Path, v.Cand.Branch, "unlock failed"})
				continue
			}
			res.Unlocked = append(res.Unlocked, v.Cand.Path)
		}
		moved = append(moved, trashed{v, dst})
		res.Removed = append(res.Removed, removedItem(v))
	}
	return moved
}

// finish prunes once, deletes trash in parallel, fires post hooks and deletes branches.
func finish(ctx context.Context, rw *refs.Writer, opt SweepOptions, moved []trashed, res *SweepResult) {
	if len(moved) == 0 {
		return
	}
	if _, err := gitx.New(opt.MainDir).Write(ctx, "worktree", "prune", "--expire=now"); err != nil {
		res.Errors = append(res.Errors, err)
	}
	rmErrs, _ := parallel.Map(context.Background(), moved, 4, func(_ context.Context, t trashed) (error, error) {
		return os.RemoveAll(t.Trash), nil
	})
	for _, err := range rmErrs {
		if err != nil {
			res.Errors = append(res.Errors, err)
		}
	}
	for _, t := range moved {
		c := t.V.Cand
		if _, err := lane.RehomeSessions(paths.ConfigDir(), c.Path, opt.MainDir); err != nil {
			res.Errors = append(res.Errors, fmt.Errorf("rehome sessions %s: %w", c.Path, err))
		}
		if _, err := hook.RunAsync(opt.MainDir, opt.MainDir, opt.CommonGitDir, hook.PostRemove, hookEnv(opt, c), ""); err != nil {
			res.Errors = append(res.Errors, err)
		}
	}
	_, _, _ = lane.SyncWorkspaceAt(ctx, opt.MainDir, opt.LanesRoot, true)
	if opt.DeleteBranches {
		deleteBranches(ctx, rw, opt, moved, res)
	}
}

// branchDeletes builds CAS deletions for safe (or forced) branches whose tip is unchanged.
func branchDeletes(moved []trashed, force bool) []refs.Update {
	var ups []refs.Update
	for _, t := range moved {
		sf := t.V.Safe
		if (sf.Safe || force) && sf.Branch != "" && sf.OID != "" && sf.OID == t.V.Cand.HeadOID {
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: "refs/heads/" + sf.Branch, OldOID: sf.OID})
		}
	}
	return ups
}

// deleteBranches submits each safe branch deletion individually so one CAS miss does not abort others.
func deleteBranches(ctx context.Context, rw *refs.Writer, opt SweepOptions, moved []trashed, res *SweepResult) {
	ups := branchDeletes(moved, opt.Force)
	if len(ups) == 0 {
		return
	}
	del := map[string]bool{}
	for _, up := range ups {
		if err := deleteOneBranch(ctx, rw, opt.MainDir, up); err != nil {
			res.Errors = append(res.Errors, err)
			continue
		}
		del[up.Ref] = true
	}
	for i := range res.Removed {
		res.Removed[i].BranchDeleted = del["refs/heads/"+res.Removed[i].Branch]
	}
}

func deleteOneBranch(ctx context.Context, rw *refs.Writer, mainDir string, up refs.Update) error {
	if rw != nil {
		return rw.Submit(ctx, up)
	}
	return refs.UpdateDirect(ctx, mainDir, up)
}
