package quality

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// queued is one edited-file row of <session>.files; JSON keeps a path with a newline or an edge space intact.
type queued struct {
	Schema int    `json:"schema"`
	Path   string `json:"path"`
}

const queueSchema = 1

func (h *handler) enqueue(session, file string) error {
	row, err := json.Marshal(queued{Schema: queueSchema, Path: file})
	if err != nil {
		return err
	}
	return fsx.AppendLine(h.listPath(session), row, 0o644)
}

// readQueue returns each queued path once, in the order written; a row of another schema is skipped.
func readQueue(list string) []string {
	data, err := os.ReadFile(list)
	if err != nil {
		return nil
	}
	var files []string
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var row queued
		if json.Unmarshal(line, &row) != nil || row.Schema != queueSchema || row.Path == "" {
			continue
		}
		if !slices.Contains(files, row.Path) {
			files = append(files, row.Path)
		}
	}
	return files
}

// claimQueue moves the list aside under a unique name and returns every claim on disk, a cut-off Stop's included.
// An edit made while Stop runs appends to a fresh list, so no row is lost to a read-then-replace.
func claimQueue(list string) []string {
	if err := os.Rename(list, fmt.Sprintf("%s%s%d", list, claimSuffix, time.Now().UnixNano())); err != nil && !os.IsNotExist(err) {
		return nil
	}
	entries, err := os.ReadDir(filepath.Dir(list))
	if err != nil {
		return nil
	}
	var claims []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(list)+claimSuffix) {
			claims = append(claims, filepath.Join(filepath.Dir(list), e.Name()))
		}
	}
	return claims
}

const claimSuffix = ".stop-"

// pass is what one Stop did with the queue: files to keep for the next Stop and formatter failures to report.
type pass struct {
	pending  []string // the deadline ended before or during their formatter
	failures []string // a formatter's own error; the file leaves the queue and the error is shown once
}

// settle is the one rule for a formatter run: a dead context keeps the files, any other error is reported.
func (p *pass) settle(ctx context.Context, files []string, tool string, err error, detail []byte) {
	switch {
	case ctx.Err() != nil:
		p.pending = append(p.pending, files...)
	case err != nil:
		reason, _, _ := strings.Cut(strings.TrimSpace(string(detail)), "\n")
		if reason == "" {
			reason = err.Error()
		}
		p.failures = append(p.failures, tool+" "+strings.Join(files, ", ")+": "+reason)
	}
}

// formatStop formats the files this session wrote, keeps the ones the deadline cut off and reports the rest.
func (h *handler) formatStop(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	claims := claimQueue(h.listPath(in.SessionID))
	var files []string
	for _, claim := range claims {
		for _, f := range readQueue(claim) {
			if !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	before := map[string][]byte{}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			before[f] = b
		}
	}
	done := formatFiles(ctx, files, before)
	var lines []string
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && !bytes.Equal(b, before[f]) {
			lines = append(lines, "formatted "+f)
		}
	}
	for _, failure := range done.failures {
		lines = append(lines, "could not format "+failure)
	}
	// Pending files go back on the list before the claims are dropped, so a cut-off pass repeats, never forgets.
	for _, f := range done.pending {
		if err := h.enqueue(in.SessionID, f); err != nil {
			return allow, err
		}
	}
	for _, claim := range claims {
		_ = os.Remove(claim)
	}
	if len(lines) == 0 {
		return allow, nil
	}
	allow.Action = event.ActionNotify
	allow.SystemMessage = "quality: " + strings.Join(lines, "; ")
	return allow, nil
}

// formatFiles runs gofmt -w per Go file and the Markdown fixer per .mdsmith.yml root, settling each run once.
func formatFiles(ctx context.Context, files []string, exists map[string][]byte) pass {
	_, noGofmt := exec.LookPath("gofmt")
	byRoot := map[string][]string{}
	var done pass
	for _, f := range files {
		if _, ok := exists[f]; !ok {
			continue // deleted since the edit
		}
		switch strings.ToLower(filepath.Ext(f)) {
		case ".go":
			if noGofmt != nil {
				continue
			}
			res, err := proc.Run(ctx, proc.Spec{Dir: filepath.Dir(f), Name: "gofmt", Args: []string{"-w", f}})
			done.settle(ctx, []string{f}, "gofmt", err, res.Stderr)
		case ".md":
			if root := mdsmithRoot(f); root != "" {
				byRoot[root] = append(byRoot[root], f)
			}
		}
	}
	for _, root := range slices.Sorted(maps.Keys(byRoot)) {
		done.settle(ctx, byRoot[root], "mdsmith", analyze.FixMarkdown(ctx, root, byRoot[root], ""), nil)
	}
	return done
}
