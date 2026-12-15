package guide

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const dagBlockBody = "Within 1 thread (main, zero subagent overhead), execute 2+ independent reads, searches, " +
	"slices, checks, or disjoint-file tasks concurrently via run_goroutines (zero-fork read/grep/glob/select/slice + " +
	"script/call/prompt; patterns: race_group/first_k, hedge_after_ms, over+select 1-turn map-reduce, trigger_rule " +
	"quorum|first_success|one_failed_eager, reads/owns RW leases, dedupe_key:auto, pool_limits bulkheads, " +
	"detach/await_id futures), or use run_script (read_only: true) for single-pass aggregation. Escalate to " +
	"claude-code graph split worktree lanes, workflow run, or agents dispatch --mode goroutines only for multi-package " +
	"edits or cross-model sweeps.\n"

const dagInTurnHint = `<dag-execution tier="in-turn">` + "\n" +
	"This main thread has run several sequential single-target reads/lookups: batch remaining independent reads, " +
	"searches, codegraph slices, and checks in 1-thread run_goroutines (read_only: true; zero subagent overhead).\n" +
	"</dag-execution>"

// dagColdPools keeps the first turn off agents that would each start cold.
const dagColdPools = "The worker pools are still warming up: do this turn's steps in this session through run_goroutines, " +
	"and dispatch agents from the next turn on.\n"

// dagWhitespace matches ECMAScript trim and \s, including BOM but not U+0085.
const dagWhitespace = "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var (
	dagListLine = regexp.MustCompile(`^(?:[-*]|\d+[.)])[` + dagWhitespace + `]`)
	dagPath     = regexp.MustCompile(`(?:internal|cmd|mods|skills|rules|docs|agents)/[A-Za-z0-9_./*-]+|` +
		`\b[A-Za-z0-9_-]+\.(?:go|ts|tsx|py|yaml|md)\b|@(?:slice|impact):[A-Za-z0-9_./:#-]+`)
	dagWordRE     = regexp.MustCompile(`\bdag\b`)
	dagActionRE   = regexp.MustCompile(`\b(?:check|inspect|verify|read|search|find|trace|compare|update|fix|install|test|build|validate|review|optimize|simplify|ensure)\b`)
	hookLookupCmd = regexp.MustCompile(`^(?:rtk\s+)?(?:rg|grep|git\s+grep|find|go\s+test|git\s+log)\b`)
	hookDagCmd    = regexp.MustCompile(`\bclaude-code\s+(?:workflow\s+run|plan\s+run|review\s+run|graph\s+split|agents\s+dispatch)\b`)
)

var (
	dagKeywords         = []string{"in parallel", "concurrently", "dag", "goroutines", "refactor", "sweep", "implement", "migrate", "fan out", "fan-out", "audit", "evaluate", "benchmark", "across ", "wave", "lanes", "worktrees", "subagents", "followed by", " && "}
	dagExplicitTerms    = []string{"run_goroutines", "goroutines", "in parallel", "concurrently", "fan out", "fan-out"}
	dagClauseConnectors = []string{" and ", " also ", " then ", " plus ", "; "}
)

// dagGuidance returns a tier-tagged <dag-execution> block on every medium/high-complexity UserPromptSubmit prompt.
func (h *handler) dagGuidance(in event.HookInput, _ string, _ []instruction.SectionID) string {
	if in.Event != event.UserPromptSubmit {
		return ""
	}
	h.resetDagTurn(in)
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
		if units >= 32 {
			break
		}
	}
	if units < 32 {
		return ""
	}
	lower := strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307"))
	score := scoreListLines(s) + scorePathTokens(s) + scoreMultiSignals(lower) + scoreExplicitDAGIntent(lower) + scoreActionClauses(lower)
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

// scoreMultiSignals counts distinct multi-step keywords in an already lowercased prompt.
func scoreMultiSignals(lower string) int {
	hits := 0
	for _, keyword := range dagKeywords {
		if strings.Contains(lower, keyword) {
			hits++
		}
	}
	return min(hits, 2)
}

func scoreExplicitDAGIntent(lower string) int {
	for _, term := range dagExplicitTerms {
		if strings.Contains(lower, term) {
			return 1
		}
	}
	if dagWordRE.MatchString(lower) {
		return 1
	}
	return 0
}

func scoreActionClauses(lower string) int {
	connHits := 0
	for _, conn := range dagClauseConnectors {
		if strings.Contains(lower, conn) {
			connHits++
		}
	}
	if connHits == 0 {
		return 0
	}
	verbs := map[string]bool{}
	for _, v := range dagActionRE.FindAllString(lower, -1) {
		verbs[v] = true
	}
	if strings.Contains(lower, "make sure") {
		verbs["make sure"] = true
	}
	if (connHits >= 1 && len(verbs) >= 3) || (connHits >= 2 && len(verbs) >= 2) {
		return 3
	}
	if connHits >= 1 && len(verbs) >= 2 {
		return 2
	}
	return 0
}

type dagTurnState struct {
	Satisfied bool `json:"satisfied,omitempty"`
	Lookups   int  `json:"lookups,omitempty"`
	Nudged    bool `json:"nudged,omitempty"`
}

func (h *handler) dagTurnPath(in event.HookInput) string {
	sid := strings.TrimSpace(in.SessionID)
	if sid == "" || in.AgentID != "" || os.Getenv("CLAUDE_CODE_DISPATCH_ID") != "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sid))
	return filepath.Join(h.stateDir, "instruction", "dag-turn-"+hex.EncodeToString(sum[:8])+".json")
}

func (h *handler) resetDagTurn(in event.HookInput) {
	if path := h.dagTurnPath(in); path != "" {
		_ = os.Remove(path)
	}
}

// preToolDagGuidance tracks sequential main-thread lookups and emits one non-blocking 1-thread run_goroutines hint.
func (h *handler) preToolDagGuidance(in event.HookInput) string {
	if in.Event != event.PreToolUse {
		return ""
	}
	path := h.dagTurnPath(in)
	if path == "" {
		return ""
	}
	var st dagTurnState
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if isHookDagCall(in) {
		if !st.Satisfied {
			st.Satisfied = true
			writeDagTurnState(path, st)
		}
		return ""
	}
	if st.Satisfied || st.Nudged || !isHookLookupCall(in) {
		return ""
	}
	st.Lookups++
	if st.Lookups >= 3 {
		st.Nudged = true
		writeDagTurnState(path, st)
		return dagInTurnHint
	}
	writeDagTurnState(path, st)
	return ""
}

func writeDagTurnState(path string, st dagTurnState) {
	if raw, err := json.Marshal(st); err == nil {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = fsx.WriteAtomic(path, raw, 0o600)
	}
}

func hookToolBase(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	if rest, ok := strings.CutPrefix(low, "mcp__"); ok {
		if _, tool, ok := strings.Cut(rest, "__"); ok {
			return tool
		}
	}
	if _, tool, ok := strings.Cut(low, "/"); ok {
		return tool
	}
	for _, srv := range []string{"harness_", "harness-mods_"} {
		if tool, ok := strings.CutPrefix(low, srv); ok {
			return tool
		}
	}
	return low
}

func isHookDagCall(in event.HookInput) bool {
	switch hookToolBase(in.ToolName) {
	case "run_goroutines", "ctx_batch", "run_script", "verify_changes", "worktree_lane", "fleet_sync":
		return true
	}
	if in.IsBash() {
		cmd, _ := in.ToolCommand()
		return hookDagCmd.MatchString(cmd)
	}
	return false
}

func isHookLookupCall(in event.HookInput) bool {
	if in.IsRead() {
		return true
	}
	switch hookToolBase(in.ToolName) {
	case "grep", "glob", "find", "grep_search", "find_by_name":
		return true
	}
	if in.IsBash() {
		cmd, _ := in.ToolCommand()
		return !strings.Contains(cmd, "claude-code") && hookLookupCmd.MatchString(strings.TrimSpace(cmd))
	}
	return false
}
