package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const formatWait = 5 * time.Second

type fileStamp struct {
	modTime time.Time
	size    int64
}

// snapshotDirty records the git root and (mtime, size) of already-dirty files before the dispatch runs.
func (r *dispatchRun) snapshotDirty(ctx context.Context) (string, map[string]fileStamp) {
	if r.spec.Workdir == "" {
		return "", nil
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitWait)
	defer cancel()
	out, err := proc.Git(gctx, r.spec.Workdir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", nil
	}
	root := strings.TrimSpace(out)
	if root == "" {
		return "", nil
	}
	files := r.changed(ctx)
	stamps := make(map[string]fileStamp, len(files))
	for _, rel := range files {
		abs := filepath.Join(root, rel)
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			stamps[abs] = fileStamp{modTime: info.ModTime(), size: info.Size()}
		}
	}
	return root, stamps
}

// formatTouched formats only files created or modified during this dispatch, never pre-existing dirty files.
func (r *dispatchRun) formatTouched(ctx context.Context, agent route.AgentID, changed []string) {
	if !r.spec.Tools || r.gitRoot == "" || len(changed) == 0 || agent == route.AgentOpencode {
		return // OpenCode formats edited files natively
	}
	var touched []string
	for _, rel := range changed {
		abs := filepath.Join(r.gitRoot, rel)
		if !analyze.Formattable(abs) {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			continue
		}
		prev, existed := r.beforeFiles[abs]
		if !existed || !info.ModTime().Equal(prev.modTime) || info.Size() != prev.size {
			touched = append(touched, abs)
		}
	}
	if len(touched) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formatWait)
	defer cancel()
	res := analyze.FormatFiles(fctx, touched)
	if len(res.Formatted) == 0 {
		return
	}
	relNames := make([]string, 0, len(res.Formatted))
	for _, abs := range res.Formatted {
		if rel, err := filepath.Rel(r.gitRoot, abs); err == nil {
			relNames = append(relNames, rel)
		} else {
			relNames = append(relNames, abs)
		}
	}
	r.appendEvent(subagents.StreamMsg{
		Timestamp: time.Now(),
		Kind:      subagents.StreamStatus,
		Text:      fmt.Sprintf("formatted %d file(s): %s", len(relNames), strings.Join(relNames, ", ")),
	})
}
