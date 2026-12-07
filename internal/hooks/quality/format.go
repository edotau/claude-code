package quality

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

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

func writeQueue(list string, files []string) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, f := range files {
		if err := enc.Encode(queued{Schema: queueSchema, Path: f}); err != nil {
			return err
		}
	}
	return fsx.WriteAtomic(list, buf.Bytes(), 0o644)
}

// formatStop formats the files this session wrote, keeps the ones it did not reach and names those that changed.
func (h *handler) formatStop(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	list := h.listPath(in.SessionID)
	files := readQueue(list)
	if len(files) == 0 {
		return allow, nil
	}
	before := map[string][]byte{}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			before[f] = b
		}
	}
	left := formatFiles(ctx, files, before)
	var changed []string
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && !bytes.Equal(b, before[f]) {
			changed = append(changed, f)
		}
	}
	if err := writeQueue(list, left); err != nil {
		return allow, err
	}
	if len(changed) == 0 {
		return allow, nil
	}
	allow.Action = event.ActionNotify
	allow.SystemMessage = "quality: formatted " + strings.Join(changed, ", ")
	return allow, nil
}

// formatFiles formats Go files and each Markdown root; it returns the files ctx ended before, for the next Stop.
func formatFiles(ctx context.Context, files []string, exists map[string][]byte) []string {
	_, noGofmt := exec.LookPath("gofmt")
	byRoot := map[string][]string{}
	var left []string
	for _, f := range files {
		if _, ok := exists[f]; !ok {
			continue // deleted since the edit
		}
		switch strings.ToLower(filepath.Ext(f)) {
		case ".go":
			if ctx.Err() != nil {
				left = append(left, f)
			} else if noGofmt == nil {
				_, _ = proc.Run(ctx, proc.Spec{Dir: filepath.Dir(f), Name: "gofmt", Args: []string{"-w", f}})
			}
		case ".md":
			if root := mdsmithRoot(f); root != "" {
				byRoot[root] = append(byRoot[root], f)
			}
		}
	}
	for _, root := range slices.Sorted(maps.Keys(byRoot)) {
		if ctx.Err() != nil {
			left = append(left, byRoot[root]...)
			continue
		}
		_ = analyze.FixMarkdown(ctx, root, byRoot[root], "")
	}
	return left
}
