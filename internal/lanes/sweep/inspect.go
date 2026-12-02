package sweep

import (
	"context"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// verdict is the read-only inspection outcome for one candidate.
type verdict struct {
	Cand     Candidate
	Keep     string // non-empty: keep with this reason
	Unlocked bool
	Safe     BranchSafety
	Err      error
}

// inspect evaluates one candidate and unlocks releasable managed locks only after all checks pass.
func inspect(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate) verdict {
	v := verdict{Cand: c}
	keep, needUnlock := checkLock(opt, c)
	if keep != "" {
		v.Keep = keep
		return v
	}
	if opt.IsInUse != nil {
		who, err := opt.IsInUse(c.Path)
		if err != nil {
			v.Keep, v.Err = "in-use check failed", err
			return v
		}
		if who != "" {
			v.Keep = "in use: " + who
			return v
		}
	}
	v = inspectState(ctx, main, opt, v)
	if v.Keep != "" || v.Err != nil || !needUnlock {
		return v
	}
	return unlockCandidate(ctx, main, opt, v)
}

// checkLock returns a keep reason, or ("", true) when a managed non-pool lock may be released.
func checkLock(opt SweepOptions, c Candidate) (string, bool) {
	if !c.Locked {
		return "", false
	}
	if c.LockReason == poolLock {
		return "pool lock", false
	}
	pid, managed := lockPID(c.LockReason)
	if !managed {
		return "locked", false
	}
	if pid > 0 && proc.Alive(pid) {
		if opt.Force || (opt.CallerPID > 0 && pid == opt.CallerPID) {
			return "", true
		}
		return "active lock", false
	}
	return "", true
}

func unlockCandidate(ctx context.Context, main *gitx.Runner, opt SweepOptions, v verdict) verdict {
	if !opt.DryRun {
		if _, err := main.Write(ctx, "worktree", "unlock", v.Cand.Path); err != nil {
			v.Keep, v.Err = "unlock failed", err
			return v
		}
	}
	v.Unlocked = true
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
