package exec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const formatWait = 5 * time.Second

// formatTouched formats and lints only files created or modified during this dispatch, never pre-existing dirty files.
func (r *dispatchRun) formatTouched(ctx context.Context, rt route.Resolved, changed []string) {
	if !r.spec.Tools || r.dirtySnap.Root == "" || len(changed) == 0 {
		return
	}
	touched := r.dirtySnap.TouchedFromRel(changed)
	if len(touched) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formatWait)
	defer cancel()
	nativeOpencode := rt.Agent == route.AgentOpencode && (rt.Runner == route.RunnerServe || rt.Runner == route.RunnerCLI)
	res := analyze.PolishFilesFor(fctx, touched, nativeOpencode)
	r.emitPolishNotes(res)
}

func (r *dispatchRun) emitPolishNotes(res analyze.PolishResult) {
	if len(res.Format.Formatted) > 0 {
		rels := make([]string, len(res.Format.Formatted))
		for i, abs := range res.Format.Formatted {
			rels[i] = analyze.RelPath(r.dirtySnap.Root, abs)
		}
		r.appendEvent(subagents.StreamMsg{
			Timestamp: time.Now(),
			Kind:      subagents.StreamStatus,
			Text:      fmt.Sprintf("formatted %d file(s): %s", len(rels), strings.Join(rels, ", ")),
		})
	}
	if len(res.Findings) > 0 {
		limit := min(len(res.Findings), 5)
		lines := make([]string, limit)
		for i := range limit {
			f := res.Findings[i]
			f.File = analyze.RelPath(r.dirtySnap.Root, f.File)
			lines[i] = analyze.FormatFindingLine(f)
		}
		r.appendEvent(subagents.StreamMsg{
			Timestamp: time.Now(),
			Kind:      subagents.StreamStatus,
			Text:      fmt.Sprintf("lint (%d): %s", len(res.Findings), strings.Join(lines, "; ")),
		})
	}
}
