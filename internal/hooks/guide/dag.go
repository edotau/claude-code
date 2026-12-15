package guide

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const dagBlockBody = "Execute independent shell/tool/slice steps as a barrier-free slot-filling DAG via " +
	"run_goroutines (zero-fork read/grep/glob/select/slice + script/call/prompt; patterns: race_group/first_k, " +
	"hedge_after_ms, over+select 1-turn map-reduce, trigger_rule quorum|first_success|one_failed_eager, " +
	"reads/owns RW leases, dedupe_key:auto, pool_limits bulkheads, detach/await_id futures), or use run_script " +
	"(read_only: true) for single-pass SQLite/JSON/multi-file aggregation. Partition multi-package edits with " +
	"claude-code graph split into disjoint worktree lanes, or use claude-code workflow run / " +
	"claude-code agents dispatch --mode goroutines --brief ...\n"

// dagColdPools keeps the first turn off agents that would each start cold.
const dagColdPools = "The worker pools are still warming up: do this turn's steps in this session through run_goroutines, " +
	"and dispatch agents from the next turn on.\n"

// dagWhitespace matches ECMAScript trim and \s, including BOM but not U+0085.
const dagWhitespace = "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var (
	dagListLine = regexp.MustCompile(`^(?:[-*]|\d+[.)])[` + dagWhitespace + `]`)
	dagPath     = regexp.MustCompile(`(?:internal|cmd|mods|skills|rules|docs|agents)/[A-Za-z0-9_./*-]+|` +
		`\b[A-Za-z0-9_-]+\.(?:go|ts|tsx|py|yaml|md)\b|@(?:slice|impact):[A-Za-z0-9_./:#-]+`)
)

var dagKeywords = []string{
	"in parallel", "concurrently", "dag", "goroutines", "refactor", "sweep", "implement", "migrate",
	"fan out", "fan-out", "audit", "evaluate", "benchmark", "across ", "wave", "lanes", "worktrees",
	"subagents", "followed by", " && ",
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
	body := dagBlockBody
	if h.poolsCold() {
		body += dagColdPools
	}
	return `<dag-execution tier="` + tier + `">` + "\n" + body + "</dag-execution>"
}

// poolsCold reports that the daemon keeps worker pools but none of its OpenCode servers or Pi workers is up yet.
func (h *handler) poolsCold() bool {
	files, _ := filepath.Glob(filepath.Join(h.stateDir, "coworkers", "*.json"))
	if _, err := os.Stat(filepath.Join(h.stateDir, "coworkers")); err != nil {
		return false
	}
	up := map[route.Runner]bool{}
	for _, file := range files {
		var rec servers.ServerRuntime
		raw, err := os.ReadFile(file)
		if err == nil && json.Unmarshal(raw, &rec) == nil && rec.Status == servers.ServerUp && proc.Alive(rec.PID, rec.Start) {
			up[route.Runner(rec.Runner)] = true
		}
		if up[route.RunnerPi] && up[route.RunnerServe] {
			return false
		}
	}
	return true
}

// dagComplexityTier mirrors mods/dag-flow's classifyDagComplexity, with empty denoting low (no guidance).
func dagComplexityTier(prompt string) string {
	s := strings.Trim(stripCodeSpans(prompt), dagWhitespace)
	if strings.HasPrefix(s, "/") {
		return ""
	}
	units := 0
	for _, r := range s {
		units += utf16.RuneLen(r)
		if units >= 50 {
			break
		}
	}
	if units < 50 {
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
		if dagListLine.MatchString(strings.Trim(line, dagWhitespace)) {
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
	for _, target := range dagPath.FindAllString(s, -1) {
		seen[target] = true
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

// ECMAScript lowercases dotted capital I to two code points, unlike Go's simple case mapping.
func scoreMultiSignals(s string) int {
	lower := strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307"))
	hits := 0
	for _, keyword := range dagKeywords {
		if strings.Contains(lower, keyword) {
			hits++
		}
	}
	return min(hits, 2)
}
