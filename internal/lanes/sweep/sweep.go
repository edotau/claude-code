package sweep

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// SweepOptions configures one sweep.
type SweepOptions struct {
	MainDir, LanesRoot, CommonGitDir, TargetRef string
	Force, DeleteBranches, DryRun               bool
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
	if v.Unlocked {
		res.Unlocked = append(res.Unlocked, v.Cand.Path)
	}
	if v.Keep != "" {
		res.Kept = append(res.Kept, KeptItem{v.Cand.Path, v.Cand.Branch, v.Keep})
		return
	}
	*ok = append(*ok, v)
}

func removedItem(v verdict) RemovedItem {
	reason := "landed"
	if v.Safe.Safe {
		reason = "landed: " + v.Safe.Method
	} else if v.Cand.Branch != "" {
		reason = "forced"
	}
	return RemovedItem{Path: v.Cand.Path, Branch: v.Cand.Branch, Reason: reason}
}

func hookEnv(opt SweepOptions, c Candidate) hook.Env {
	return hook.Env{Name: filepath.Base(c.Path), Path: c.Path, Branch: c.Branch,
		Target: opt.TargetRef, Commit: c.HeadOID, Root: opt.MainDir}
}

// trashAll runs pre-remove hooks and renames each worktree into .trash, deepest first.
func trashAll(ctx context.Context, opt SweepOptions, ok []verdict, res *SweepResult) []trashed {
	trash := filepath.Join(opt.LanesRoot, trashDir)
	var moved []trashed
	for _, v := range ok {
		hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r := hook.Run(hctx, v.Cand.Path, opt.MainDir, opt.CommonGitDir, hook.PreRemove, hookEnv(opt, v.Cand), nil)
		cancel()
		if r.Err != nil {
			fmt.Fprintf(os.Stderr, "warning: pre-remove hook failed for %s: %v\n", v.Cand.Path, r.Err)
		}
		dst := filepath.Join(trash, fmt.Sprintf("%s-%d", filepath.Base(v.Cand.Path), time.Now().UnixNano()))
		err := os.MkdirAll(trash, 0o755)
		if err == nil {
			err = os.Rename(v.Cand.Path, dst)
		}
		if err != nil {
			res.Errors = append(res.Errors, err)
			res.Kept = append(res.Kept, KeptItem{v.Cand.Path, v.Cand.Branch, "rename failed"})
			continue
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
	_, _ = parallel.Map(ctx, moved, 4, func(_ context.Context, t trashed) (struct{}, error) {
		if err := os.RemoveAll(t.Trash); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	for _, t := range moved {
		c := t.V.Cand
		if _, err := hook.RunAsync(opt.MainDir, opt.MainDir, opt.CommonGitDir, hook.PostRemove, hookEnv(opt, c), ""); err != nil {
			res.Errors = append(res.Errors, err)
		}
	}
	if opt.DeleteBranches {
		deleteBranches(ctx, rw, opt, moved, res)
	}
}

// branchDeletes builds CAS deletions for safe branches whose tip is unchanged.
func branchDeletes(moved []trashed) []refs.Update {
	var ups []refs.Update
	for _, t := range moved {
		sf := t.V.Safe
		if sf.Safe && sf.OID != "" && sf.OID == t.V.Cand.HeadOID {
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: "refs/heads/" + sf.Branch, OldOID: sf.OID})
		}
	}
	return ups
}

// deleteBranches submits all safe branch deletions as one CAS batch.
func deleteBranches(ctx context.Context, rw *refs.Writer, opt SweepOptions, moved []trashed, res *SweepResult) {
	ups := branchDeletes(moved)
	if len(ups) == 0 {
		return
	}
	var err error
	if rw != nil {
		err = rw.Submit(ctx, ups...)
	} else {
		err = refs.UpdateDirect(ctx, opt.MainDir, ups...)
	}
	if err != nil {
		res.Errors = append(res.Errors, err)
		return
	}
	del := map[string]bool{}
	for _, u := range ups {
		del[u.Ref] = true
	}
	for i := range res.Removed {
		res.Removed[i].BranchDeleted = del["refs/heads/"+res.Removed[i].Branch]
	}
}
