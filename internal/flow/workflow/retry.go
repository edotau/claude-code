package workflow

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

const (
	maxStageRetries = 5
	retryBackoff    = 2 * time.Second // first pause between tries of one stage; doubles up to retryCap
	retryCap        = time.Minute
)

// retryLimit is the stage's retry count capped at maxStageRetries; a clamp is reported on the event stream.
func (r *execution) retryLimit(st skilldoc.Stage) int {
	n := max(0, st.OnFail.Retry)
	if n > maxStageRetries {
		r.emit(StreamEvent{Kind: EventStageStatus, Stage: st.Key, Delta: fmt.Sprintf("on_fail retry %d clamped to %d", n, maxStageRetries)})
		return maxStageRetries
	}
	return n
}

// cooldown waits before the next try of a failed stage; it returns false when the context ended first.
func (r *execution) cooldown(ctx context.Context, key string, attempt int) bool {
	d := r.engine.RetryBackoff
	if d == 0 {
		d = retryBackoff
	}
	if d < 0 {
		return ctx.Err() == nil
	}
	d = min(d<<min(attempt, 10), retryCap)
	d = d/2 + rand.N(d/2+1) // jitter spreads simultaneous slices apart
	r.emit(StreamEvent{Kind: EventStageStatus, Stage: key, Status: status.WorkRunning,
		Delta: fmt.Sprintf("retry %d after %s cooldown", attempt+1, d.Round(time.Millisecond))})
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
