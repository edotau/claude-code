package exec

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
)

// notRun marks a verification line of a run that never executed a command.
const notRun = " (not run: no command was executed)"

// quietTools are the agents' tools that cannot run a command; any other tool may have run the claimed check.
var quietTools = []string{"read", "view", "read_file", "grep", "rg", "glob", "find", "ls", "edit", "write", "patch", "apply_patch",
	"edit_file", "file_change", "update_steps", "handback", "websearch", "webfetch", "toolsearch", "skill", "reportfindings", "structuredoutput",
	"ctx_search", "graph_slice"}

// mayRunCommand reports a tool call that could have executed a command.
func mayRunCommand(tool string) bool {
	return !slices.Contains(quietTools, strings.ToLower(strings.TrimSpace(tool)))
}

// claimsRun reports a verification line that says a command succeeded.
func claimsRun(line string) bool {
	low := strings.ToLower(line)
	return strings.Contains(low, "exit 0") || strings.Contains(low, "exit code 0") || strings.Contains(low, "passed")
}

// correctReport fixes a report's claims against what the run did, so no reader takes them as evidence.
func (r *dispatchRun) correctReport(ctx context.Context, c *subagents.Completion) {
	if c.Handback == nil {
		return
	}
	hb := *c.Handback
	if !r.ranCommand && r.spec.SessionID == "" && slices.ContainsFunc(hb.Verify, claimsRun) {
		hb.Verify = slices.Clone(hb.Verify)
		for i, line := range hb.Verify {
			if claimsRun(line) {
				hb.Verify[i] = line + notRun
			}
		}
	}
	if note := r.missingEdits(ctx, hb, c.Evidence); note != "" {
		hb.Unfixed = append(slices.Clone(hb.Unfixed), note)
	} else if c.Evidence.NoEdit && len(hb.Unfixed) == 0 {
		hb.Unfixed = []string{"no file changed: the run owned files to edit and left the workdir unchanged"}
	}
	if slices.Equal(hb.Verify, c.Handback.Verify) && len(hb.Unfixed) == len(c.Handback.Unfixed) {
		return
	}
	c.Handback = &hb
	var report map[string]any
	if json.Unmarshal(c.Structured, &report) != nil {
		return
	}
	report["verify"], report["unfixed"] = hb.Verify, hb.Unfixed
	if raw, err := json.Marshal(report); err == nil {
		c.Structured = raw
	}
}

// missingEdits names reported edits that the work directory lacks; those of the previous step are its, not the run's.
func (r *dispatchRun) missingEdits(ctx context.Context, hb subagents.Handback, ev subagents.ExecutionEvidence) string {
	if len(hb.Changes) == 0 || ev.ReadOnly || ev.Workspace != "unchanged" || r.spec.SessionID != "" ||
		workdirHead(ctx, r.spec.Workdir) != r.rec.Head {
		return ""
	}
	_, earlier, _ := strings.Cut(r.spec.Prompt, subagents.PreviousHandback)
	var files []string
	for _, ch := range hb.Changes {
		if ch.File != "" && !strings.Contains(earlier, ch.File) {
			files = append(files, ch.File)
		}
	}
	if len(files) == 0 {
		return ""
	}
	return "reported edits are not in " + r.spec.Workdir + ": " + strings.Join(files, ", ")
}
