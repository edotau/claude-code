package exec

import (
	"context"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// overflowWords are how agents and providers name a request over the model's context window.
var overflowWords = []string{"prompt is too long", "context limit", "context window", "context length", "maximum context"}

// refitPrompt follows the task; its verbs are the window and the failed try's error.
const refitPrompt = `

An earlier try at this task stopped because one step brought in more text than the model holds (%s): %s
Its edits, if any, are still in the working directory. Start again in smaller steps: open one file, or one part of a
large file, per step, write down what you need from it, and only then open the next.`

// overflowed reports a try that failed on the model's context window, after whatever compaction its agent does.
func overflowed(try HopTry) bool {
	if try.Status != status.DispatchFailed {
		return false
	}
	text := strings.ToLower(try.Error)
	for _, w := range overflowWords {
		if strings.Contains(text, w) {
			return true
		}
	}
	return try.ErrorKind == status.ErrContext
}

// refit runs an overflowed task once more in a fresh session that is told to take smaller steps.
func (r *dispatchRun) refit(ctx context.Context, out hopOutcome, tries []HopTry) (hopOutcome, []HopTry) {
	if !overflowed(out.try) || !r.spec.Tools || ctx.Err() != nil {
		return out, tries
	}
	window := "its window"
	if n := out.try.Route.ContextWindow; n > 0 {
		window = fmt.Sprintf("%d tokens", n)
	}
	why := fmt.Sprintf(refitPrompt, window, textx.Truncate(out.try.Error, 300))
	return r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) { s.Prompt, s.SessionID = s.Prompt+why, "" })
}
