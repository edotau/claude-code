package agents

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// collectorLabel names the pool tree a fan-out folds its patches in, so its work is accepted once it has a home.
const collectorLabel = "fan-out-collector"

// fanOutDelivery says where a fan-out's combined edits are: uncommitted in the caller's folder, or kept under Ref.
type fanOutDelivery struct {
	Applied bool     `json:"applied"`
	Files   []string `json:"files"`
	Ref     string   `json:"ref,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

// deliverFanOut puts the combined edits in the caller's folder, or keeps them under a ref when they cannot go there.
func deliverFanOut(
	ctx context.Context, mgr *lane.Pool, repoRoot, base string, res status.ResultStatus, c *subagents.Consolidation,
) (*fanOutDelivery, error) {
	if c == nil || repoRoot == "" || c.Tip == "" {
		return nil, nil
	}
	files, err := gitx.DiffNames(ctx, repoRoot, base, c.Tip)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	out := &fanOutDelivery{Files: files}
	if out.Reason, err = blockedDelivery(ctx, repoRoot, res, files); err != nil {
		return out, err
	}
	if out.Reason == "" {
		patch, err := gitx.ReadPatch(ctx, repoRoot, base, c.Tip)
		if err != nil {
			return out, err
		}
		got, err := gitx.ApplyWorktree(ctx, repoRoot, patch)
		if err != nil {
			return out, err
		}
		if out.Applied = got.Applied; !got.Applied {
			out.Reason = "the edits do not apply to the folder as it is now: " + strings.TrimSpace(got.Output)
		}
	}
	if !out.Applied {
		ref := "refs/lanes-kept/fan-out-" + shortSHA(c.Tip)
		old, _, err := gitx.ReadRef(ctx, repoRoot, ref)
		if err != nil {
			return out, err
		}
		if err := gitx.CASUpdate(ctx, repoRoot, ref, c.Tip, old); err != nil {
			return out, err
		}
		out.Ref = ref
	}
	mgr.Accept(collectorLabel, false)
	return out, nil
}

// blockedDelivery says why the edits must not touch the folder: an unfinished run, or files with uncommitted changes.
func blockedDelivery(ctx context.Context, repoRoot string, res status.ResultStatus, files []string) (string, error) {
	if res != status.ResultOK {
		return "the fan-out ended " + string(res), nil
	}
	dirty, err := gitx.StatusPorcelain(ctx, repoRoot)
	if err != nil {
		return "", err
	}
	var both []string
	for _, f := range files {
		if slices.ContainsFunc(dirty, func(d string) bool { return d == f || (len(d) > 3 && d[3:] == f) }) {
			both = append(both, f)
		}
	}
	if len(both) > 0 {
		return "these files have uncommitted changes: " + strings.Join(both, ", "), nil
	}
	return "", nil
}

// writeHandbacks prints each leaf's id and what it handed back, so the caller needs no second command to read it.
func writeHandbacks(w io.Writer, leaves []subagents.LeafOutcome) {
	for _, l := range leaves {
		fmt.Fprintf(w, "  [%d] %s  status=%s\n", l.Index, l.ID, l.Status)
		var lines []string
		if h := l.Handback; h != nil {
			lines = strings.Split(strings.TrimSpace(h.Summary), "\n")
			if len(h.Unfixed) > 0 {
				lines = append(lines, "unfixed: "+strings.Join(h.Unfixed, "; "))
			}
			if len(h.NeedsOwns) > 0 {
				lines = append(lines, "needs_owns: "+strings.Join(h.NeedsOwns, ", "))
			}
		}
		if l.Err != nil {
			lines = append(lines, "error: "+l.Err.Error())
		}
		for _, line := range lines {
			if line = strings.TrimRight(line, " \t\r"); line != "" {
				fmt.Fprintf(w, "      %s\n", line)
			}
		}
	}
}

// writeDelivery tells a person where the edits are and, when they were kept aside, how to take them.
func writeDelivery(w io.Writer, base string, d *fanOutDelivery) {
	switch {
	case d == nil:
	case d.Applied:
		fmt.Fprintf(w, "edits: %d files, uncommitted in your folder\n", len(d.Files))
	default:
		fmt.Fprintf(w, "edits: not applied, %s\n  kept as %s; take them with: git cherry-pick --no-commit %s..%s\n",
			d.Reason, d.Ref, shortSHA(base), d.Ref)
	}
}
