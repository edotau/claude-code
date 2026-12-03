package sweep

import (
	"context"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// verdict is the read-only inspection outcome for one candidate.
type verdict struct {
	Cand       Candidate
	Keep       string // non-empty: keep with this reason
	NeedUnlock bool   // managed lock to release once the rename into trash succeeds
	Safe       BranchSafety
	Err        error
}

// inspect evaluates one candidate read-only; trashAll releases the lock after the rename.
func inspect(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate) verdict {
	v := verdict{Cand: c}
	keep, needUnlock := checkLock(opt, c)
	if keep != "" {
		v.Keep = keep
		return v
	}
	if v.Keep, v.Err = inUse(opt, c.Path); v.Keep != "" {
		return v
	}
	v = markFresh(ctx, opt, inspectState(ctx, main, opt, v))
	v.NeedUnlock = needUnlock && v.Keep == ""
	return v
}

// inUse returns a keep reason when a session holds path or the check fails.
func inUse(opt SweepOptions, path string) (string, error) {
	if opt.IsInUse == nil {
		return "", nil
	}
	who, err := opt.IsInUse(path)
	if err != nil {
		return "in-use check failed", err
	}
	if who != "" {
		return "in use: " + who, nil
	}
	return "", nil
}

// checkLock returns a keep reason, or ("", true) when a managed non-pool lock may be released.
func checkLock(opt SweepOptions, c Candidate) (string, bool) {
	if !c.Locked {
		return "", false
	}
	if c.LockReason == poolLock {
		return "pool lock", false
	}
	pid, pst, managed := lockHolder(c.LockReason)
	if !managed {
		return "locked", false
	}
	if holderAlive(pid, pst) {
		if opt.Force || (opt.CallerPID > 0 && pid == opt.CallerPID) {
			return "", true
		}
		return "active lock", false
	}
	return "", true
}

// holderAlive reports whether pid still is the locker: a live pid whose start token differs from the one the
// lock recorded is a reused pid. A legacy lock (empty pst) or an unreadable live token stays PID-only protected.
func holderAlive(pid int, pst string) bool {
	if pid <= 0 || !proc.Alive(pid) {
		return false
	}
	if pst == "" {
		return true
	}
	live, err := proc.StartTime(pid)
	return err != nil || live == pst
}

// markFresh keeps a removable lane with no commits of its own (HEAD equals its create-time base) under KeepFresh.
func markFresh(ctx context.Context, opt SweepOptions, v verdict) verdict {
	if v.Keep != "" || v.Err != nil || !opt.KeepFresh || opt.Force {
		return v
	}
	base, err := gitx.New(v.Cand.Path).RevParse(ctx, refs.WorktreeBaseRef)
	if err == nil && base != "" && base == v.Cand.HeadOID {
		v.Keep = "fresh"
	}
	return v
}

// inspectState checks tree cleanliness and branch or detached-HEAD safety.
func inspectState(ctx context.Context, main *gitx.Runner, opt SweepOptions, v verdict) verdict {
	c := v.Cand
	st, err := gitx.New(c.Path).StatusV2(ctx)
	if err != nil {
		v.Keep, v.Err = "status failed", err
		return v
	}
	if len(st) > 0 && !opt.Force {
		v.Keep = "dirty"
		return v
	}
	if c.Branch == "" {
		return inspectDetached(ctx, main, opt, v)
	}
	if opt.Force && !opt.DeleteBranches {
		return v
	}
	if v.Safe, err = CheckBranchSafe(ctx, main, opt.TargetRef, c.Branch); err != nil {
		v.Keep, v.Err = "safety check failed", err
		return v
	}
	if !v.Safe.Safe && !opt.Force {
		v.Keep = "unlanded commits"
	}
	return v
}

// inspectDetached verifies a detached HEAD is landed before removal unless Force is set.
func inspectDetached(ctx context.Context, main *gitx.Runner, opt SweepOptions, v verdict) verdict {
	if opt.Force {
		return v
	}
	oid := v.Cand.HeadOID
	if oid == "" {
		v.Keep = "detached unlanded commits"
		return v
	}
	if ok, err := main.IsAncestor(ctx, oid, opt.TargetRef); err != nil {
		v.Keep, v.Err = "safety check failed", err
		return v
	} else if ok {
		v.Safe = BranchSafety{OID: oid, Safe: true, Method: "ancestor"}
		return v
	}
	same, err := treeUnchanged(ctx, main, opt.TargetRef, oid)
	if err != nil {
		v.Keep, v.Err = "safety check failed", err
		return v
	}
	if same {
		v.Safe = BranchSafety{OID: oid, Safe: true, Method: "merge-tree-noop"}
		return v
	}
	v.Keep = "detached unlanded commits"
	return v
}
