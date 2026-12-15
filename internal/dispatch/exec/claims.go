package exec

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
)

// notRun marks a verification line of a run that never executed a command.
const notRun = " (not run: no command was executed)"

// quietTools are the agents' tools that cannot run a command; any other tool may have run the claimed check.
var quietTools = []string{"read", "view", "read_file", "grep", "rg", "glob", "find", "ls", "edit", "write", "patch", "apply_patch",
	"edit_file", "file_change", "update_steps", "handback", "websearch", "webfetch", "toolsearch", "skill", "reportfindings",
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

// markUnrun corrects a report that claims checks its run never made, so no reader takes them as evidence.
func (r *dispatchRun) markUnrun(c *subagents.Completion) {
	if r.ranCommand || c.Handback == nil || r.spec.SessionID != "" || !slices.ContainsFunc(c.Handback.Verify, claimsRun) {
		return
	}
	hb := *c.Handback
	hb.Verify = slices.Clone(hb.Verify)
	for i, line := range hb.Verify {
		if claimsRun(line) {
			hb.Verify[i] = line + notRun
		}
	}
	c.Handback = &hb
	var report map[string]any
	if json.Unmarshal(c.Structured, &report) != nil {
		return
	}
	report["verify"] = hb.Verify
	if raw, err := json.Marshal(report); err == nil {
		c.Structured = raw
	}
}
