package ask

import (
	"context"
	"os"
	"slices"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// finishReviewLoop reports the round and the land stage's failure, if any, then closes the job.
func finishReviewLoop(ctx context.Context, d *reviewLoop, job *agent.Record, stop string) int {
	rc := d.finish(ctx, stop)
	if d.landErr != nil { // the land stage ran before this report; its failure is the loop's
		closeLoopJob(job, d.landErr)
		return helptext.Fail("review loop: land: %v", d.landErr)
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

// landReviewLoop routes reviewed lanes through the Lanes v2 merge train.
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
	return landReviewLoopV2(ctx, repo, d, out)
}
