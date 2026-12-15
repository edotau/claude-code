package exec

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	// deadlineStretch is how many times its asked time a run may take while it keeps working.
	deadlineStretch = 2
	// recentWork is how fresh the last event must be for a run at its limit to count as working.
	recentWork = 2 * time.Minute
	// wrapUpTime is what a run past its limit gets to write its report.
	wrapUpTime = 3 * time.Minute
)

const wrapUpPrompt = "Time is up for this task. Stop working and report now from what you already have: what you found and " +
	"changed, with file:line, and every step that is not finished, so the next agent can go on from there."

// moreTime extends the deadline of a run that is still working, by half its asked time up to the stretch; 0 ends it.
func (r *dispatchRun) moreTime() time.Duration {
	asked, now := r.spec.Budget.Deadline, time.Now()
	left := time.Until(r.rec.Time.Add(deadlineStretch * asked))
	if asked <= 0 || left <= 0 || now.Sub(r.rec.Evidence.LastActivity) > recentWork {
		return 0
	}
	more := min(asked/2, left)
	r.deadline = now.Add(more)
	var st stream
	r.take(subagents.StreamMsg{Timestamp: r.rec.Evidence.LastActivity, Kind: subagents.StreamStatus,
		Text: fmt.Sprintf("still working at its %s limit: %s more", asked, more.Round(time.Second))}, &st)
	return more
}

// wrapUp asks a run cut off by its deadline or by silence to report, in the same session, what it has so far.
func (r *dispatchRun) wrapUp(ctx context.Context, out hopOutcome, tries []HopTry) (hopOutcome, []HopTry) {
	if out.limit == nil || out.session == "" || ctx.Err() != nil ||
		(out.limit.Budget != meter.BudgetDeadline && out.limit.Budget != meter.BudgetIdle) {
		return out, tries
	}
	deadline := r.deadline
	defer func() { r.deadline = deadline }()
	r.deadline = time.Now().Add(wrapUpTime)
	report, tries := r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) {
		s.Budget.Deadline, s.SessionID, s.Prompt = wrapUpTime, out.session, wrapUpPrompt
		if len(s.OutputSchema) > 0 {
			s.Prompt += "\nSend it as one JSON object of this shape:\n" + textx.SchemaShape(s.OutputSchema)
		}
	})
	if report.try.Status != status.DispatchOK {
		return out, tries
	}
	report.limit = out.limit
	return report, tries
}
