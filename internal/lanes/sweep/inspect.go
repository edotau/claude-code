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

// inspect evaluates one candidate; stale managed locks are released unless DryRun.
func inspect(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate) verdict {
	v := verdict{Cand: c}
	if c.Locked {
		if v.Keep = lockVerdict(ctx, main, opt, c, &v); v.Keep != "" || v.Err != nil {
			return v
		}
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
	return inspectState(ctx, main, opt, v)
}

// lockVerdict returns a keep reason, or "" when the lock was stale and released.
func lockVerdict(ctx context.Context, main *gitx.Runner, opt SweepOptions, c Candidate, v *verdict) string {
	pid, managed := lockPID(c.LockReason)
	if !managed {
		return "locked"
	}
	if pid > 0 && proc.Alive(pid) {
		return "active lock"
	}
	if !opt.DryRun {
		if _, err := main.Write(ctx, "worktree", "unlock", c.Path); err != nil {
			v.Err = err
			return "unlock failed"
		}
	}
	v.Unlocked = true
	return ""
}

// inspectState checks tree cleanliness and branch safety.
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
	if c.Branch == "" || (opt.Force && !opt.DeleteBranches) {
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
