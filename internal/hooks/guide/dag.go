package guide

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const dagBlockBody = "Execute independent shell/tool/slice steps as a barrier-free slot-filling DAG via " +
	"run_goroutines (zero-fork read/grep/glob/select/slice + script/call/prompt; patterns: race_group/first_k, " +
	"hedge_after_ms, over+select 1-turn map-reduce, trigger_rule quorum|first_success|one_failed_eager, " +
	"reads/owns RW leases, dedupe_key:auto, pool_limits bulkheads, detach/await_id futures), or use run_script " +
	"(read_only: true) for single-pass SQLite/JSON/multi-file aggregation. Partition multi-package edits with " +
	"claude-code graph split into disjoint worktree lanes, or use claude-code workflow run / " +
	"claude-code agents dispatch --mode goroutines --brief ...\n"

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
	"refactor",
	"implement",
	"migrate",
	"fan out",
	"fan-out",
	"benchmark",
	"worktree",
	"lanes",
	"wave",
	"packages",
}

var dagActionVerbs = []string{
	"run ", "execute ", "check ", "build ", "test ", "verify ", "inspect ", "update ", "fix ", "deploy ",
	"refactor ", "implement ", "sweep ", "migrate ", "audit ",
}

var dagPathMarkers = []string{
	"internal/", "cmd/", "mods/", "skills/", "rules/", "docs/", "agents/", ".go", ".ts", ".tsx", ".py",
}

// dagGuidance returns a tier-tagged <dag-execution> block on every medium/high-complexity UserPromptSubmit prompt.
func (h *handler) dagGuidance(in event.HookInput, _ string, _ []instruction.SectionID) string {
	if in.Event != event.UserPromptSubmit {
		return ""
	}
	tier := dagComplexityTier(in.TypedPrompt())
	if tier == "" {
		return ""
	}
	return `<dag-execution tier="` + tier + `">` + "\n" + dagBlockBody + "</dag-execution>"
}

// needsDAGGuidance reports whether an interactive prompt exceeds the low-complexity DAG threshold.
func needsDAGGuidance(prompt string) bool {
	return dagComplexityTier(prompt) != ""
}

// dagComplexityTier classifies a prompt as high, medium, or empty based on list, path, and multi-step signals.
func dagComplexityTier(prompt string) string {
	s := strings.TrimSpace(prompt)
	if len(s) < 50 || strings.HasPrefix(s, "/") {
		return ""
	}
	score := scoreListLines(s) + scorePathTokens(s) + scoreMultiSignals(s)
	if score >= 5 {
		return "high"
	}
	if score >= 3 {
		return "medium"
	}
	return ""
}

func scoreListLines(s string) int {
	count := 0
	for line := range strings.SplitSeq(s, "\n") {
		if isListLine(strings.TrimSpace(line)) {
			count++
		}
	}
	if count >= 4 {
		return 3
	}
	if count >= 2 {
		return 2
	}
	return 0
}

func scorePathTokens(s string) int {
	seen := map[string]bool{}
	for tok := range strings.FieldsSeq(s) {
		clean := strings.Trim(tok, "`,.;:()[]\"'")
		if clean != "" && containsAny(clean, dagPathMarkers) {
			seen[clean] = true
		}
	}
	if len(seen) >= 4 {
		return 3
	}
	if len(seen) >= 2 {
		return 2
	}
	if len(seen) == 1 {
		return 1
	}
	return 0
}

func scoreMultiSignals(s string) int {
	score := 0
	if countBacktickSpans(s) >= 2 {
		score += 2
	}
	lower := strings.ToLower(s)
	hasVerb := containsAny(lower, dagActionVerbs)
	if hasVerb && (strings.Contains(s, "&&") || strings.Contains(s, "; ")) {
		score += 2
	}
	hits := countMatches(lower, dagKeywords)
	if hits >= 2 {
		score += 2
	} else if hits == 1 && (hasVerb || strings.Contains(s, "`") || strings.Contains(s, ",") || strings.Contains(lower, " and ")) {
		score++
	}
	return score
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

func countBacktickSpans(s string) int {
	return strings.Count(s, "`") / 2
}

func countMatches(s string, needles []string) int {
	n := 0
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			n++
		}
	}
	return n
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}
