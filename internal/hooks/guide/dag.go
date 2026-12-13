package guide

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const dagSectionID instruction.SectionID = "harness/dag#barrier-free"

const dagBlockText = "<dag-execution>\n" +
	"Execute independent shell/tool/slice steps as a barrier-free slot-filling DAG via run_goroutines " +
	"(declaring key + optional after/owns, read_only: true for lookups; tasks start immediately as slots open " +
	"and dependencies clear, with no wave barriers or subagent overhead), or use run_script (read_only: true) " +
	"for single-pass SQLite/JSON/multi-file aggregation. For multi-agent work, use " +
	"claude-code agents dispatch --mode goroutines --brief ...\n" +
	"</dag-execution>"

var dagKeywords = []string{
	"in parallel",
	"concurrently",
	"dag",
	"goroutines",
	"series of commands",
	"all three",
	"across all",
	"across ",
	"sweep",
	"audit",
	"evaluate",
	"compare",
}

var dagActionVerbs = []string{
	"run ", "execute ", "check ", "build ", "test ", "verify ", "inspect ", "update ", "fix ", "deploy ",
}

// dagGuidance returns the once-per-window <dag-execution> block on multi-step UserPromptSubmit prompts.
func (h *handler) dagGuidance(in event.HookInput, window string, exclude []instruction.SectionID) string {
	if in.Event != event.UserPromptSubmit || slices.Contains(exclude, dagSectionID) {
		return ""
	}
	if !needsDAGGuidance(in.TypedPrompt()) {
		return ""
	}
	_ = instruction.RecordSeenScope(h.stateDir, window, []instruction.SectionID{dagSectionID}, nil)
	return dagBlockText
}

// needsDAGGuidance reports whether an interactive prompt describes a multi-step or parallelizable task list.
func needsDAGGuidance(prompt string) bool {
	s := strings.TrimSpace(prompt)
	if len(s) < 60 || strings.HasPrefix(s, "/") {
		return false
	}
	if countActionListLines(s) >= 3 {
		return true
	}
	return hasMultiCommandSignal(s)
}

func countActionListLines(s string) int {
	count := 0
	for line := range strings.SplitSeq(s, "\n") {
		if isListLine(strings.TrimSpace(line)) {
			count++
		}
	}
	return count
}

func isListLine(line string) bool {
	if len(line) < 3 {
		return false
	}
	if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
		return true
	}
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(line) && (line[i] == '.' || line[i] == ')') && line[i+1] == ' '
}

func hasMultiCommandSignal(s string) bool {
	if countBacktickSpans(s) >= 2 {
		return true
	}
	lower := strings.ToLower(s)
	hasVerb := containsAny(lower, dagActionVerbs)
	if hasVerb && (strings.Contains(s, "&&") || strings.Contains(s, "; ")) {
		return true
	}
	if !containsAny(lower, dagKeywords) {
		return false
	}
	return hasVerb || strings.Contains(s, "`") || strings.Contains(s, ",") || strings.Contains(lower, " and ")
}

func countBacktickSpans(s string) int {
	return strings.Count(s, "`") / 2
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}
