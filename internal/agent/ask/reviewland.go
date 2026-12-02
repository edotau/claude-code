package ask

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// finishReviewLoop reports the round, stamps v2 review notes, then lands an eligible lane before closing the job.
func finishReviewLoop(ctx context.Context, d *reviewLoop, job *agent.Record, stop string) int {
	rc := d.finish(ctx, stop)
	if rc == 0 && landable(d, stop) && d.conceptDir == "" {
		if err := stampV2Review(ctx, d); err != nil {
			loopLogf("v2 review note skipped: %v", err)
		}
	}
	if rc == 0 && d.o.Land && landable(d, stop) {
		if err := landReviewLoop(ctx, d); err != nil {
			closeLoopJob(job, err)
			return helptext.Fail("review loop: land: %v", err)
		}
	}
	closeLoopJob(job, loopExitErr(rc, "review loop stopped: %s, %d open", stop, len(d.lastOpen())))
	return rc
}

// landable accepts a clean stop, or a final review leaving no open MEDIUM+ findings.
func landable(d *reviewLoop, stop string) bool {
	return stop == "clean" || stop == stopFinal && !slices.ContainsFunc(d.lastOpen(), func(f roundFinding) bool {
		return f.serious(defaultFixBar)
	})
}

// landReviewLoop routes through Lanes v2 train when enabled, else delegates to v1 worktree.Land.
func landReviewLoop(ctx context.Context, d *reviewLoop) error {
	repo, err := worktree.ResolveRepo(d.root)
	if err != nil {
		return err
	}
	if paths.CanonDeep(d.root) == paths.CanonDeep(repo.Main) { // no lane to land
		loopLogf("--land skipped: %s is the main checkout, not a linked worktree", d.root)
		return nil
	}
	out := os.Stdout
	if d.o.Format == helptext.JSON {
		out = os.Stderr // stdout already holds the single JSON result
	}
	if adapter.EngineV2Enabled() {
		return landReviewLoopV2(ctx, repo, d, out)
	}
	_, err = worktree.Land(ctx, repo, worktree.LandRequest{
		Name: filepath.Base(d.root), ResolveAgent: cmp.Or(d.o.ResolveAgent, d.fixer),
		Out: out, Err: os.Stderr,
		ShowPlan:     func(*worktree.LandPlan) {},
		ShowResolved: func(*worktree.LandResult) {},
	})
	return err
}
