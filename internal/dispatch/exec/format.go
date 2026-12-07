package exec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const formatWait = 5 * time.Second

// formatTouched formats and lints only files created or modified during this dispatch, never pre-existing dirty files.
func (r *dispatchRun) formatTouched(ctx context.Context, agent route.AgentID, changed []string) {
	if !r.spec.Tools || r.dirtySnap.Root == "" || len(changed) == 0 {
		return
	}
	touched := r.dirtySnap.TouchedFromRel(changed)
	if len(touched) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formatWait)
	defer cancel()
	var res analyze.PolishResult
	if agent == route.AgentOpencode { // OpenCode formats edited files natively; still run repo lint checks
		res.Findings = analyze.LintFiles(fctx, touched)
	} else {
		res = analyze.PolishFiles(fctx, touched)
	}
	r.emitPolishNotes(res)
}

func (r *dispatchRun) emitPolishNotes(res analyze.PolishResult) {
	if len(res.Format.Formatted) > 0 {
		rels := relPaths(r.dirtySnap.Root, res.Format.Formatted)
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
			if rel, err := filepath.Rel(r.dirtySnap.Root, f.File); err == nil {
				f.File = rel
			}
			lines[i] = analyze.FormatFindingLine(f)
		}
		r.appendEvent(subagents.StreamMsg{
			Timestamp: time.Now(),
			Kind:      subagents.StreamStatus,
			Text:      fmt.Sprintf("lint (%d): %s", len(res.Findings), strings.Join(lines, "; ")),
		})
	}
}

func relPaths(root string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, abs := range paths {
		if rel, err := filepath.Rel(root, abs); err == nil {
			out = append(out, rel)
		} else {
			out = append(out, abs)
		}
	}
	return out
}
