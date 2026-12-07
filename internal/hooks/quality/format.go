package quality

import (
	"bytes"
	"context"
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

// formatStop formats the files this session wrote, empties the list and names the files whose bytes changed.
func (h *handler) formatStop(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	list := h.listPath(in.SessionID)
	data, err := os.ReadFile(list)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return allow, nil
	}
	var files []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(files, l) {
			files = append(files, l)
		}
	}
	before := map[string][]byte{}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			before[f] = b
		}
	}
	formatFiles(ctx, before)
	var changed []string
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && !bytes.Equal(b, before[f]) {
			changed = append(changed, f)
		}
	}
	if err := fsx.WriteAtomic(list, nil, 0o644); err != nil {
		return allow, err
	}
	if len(changed) == 0 {
		return allow, nil
	}
	allow.Action = event.ActionNotify
	allow.SystemMessage = "quality: formatted " + strings.Join(changed, ", ")
	return allow, nil
}

// formatFiles runs gofmt -w per Go file and the Markdown fixer once per .mdsmith.yml root.
func formatFiles(ctx context.Context, files map[string][]byte) {
	_, noGofmt := exec.LookPath("gofmt")
	byRoot := map[string][]string{}
	for f := range files {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".go":
			if noGofmt == nil {
				_, _ = proc.Run(ctx, proc.Spec{Dir: filepath.Dir(f), Name: "gofmt", Args: []string{"-w", f}})
			}
		case ".md":
			if root := mdsmithRoot(f); root != "" {
				byRoot[root] = append(byRoot[root], f)
			}
		}
	}
	for root, md := range byRoot {
		slices.Sort(md)
		_ = analyze.FixMarkdown(ctx, root, md, "")
	}
}
