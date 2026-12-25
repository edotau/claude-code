package guide

import (
	"cmp"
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

const dagBlockBody = "Run 2+ independent reads, searches, slices, checks or disjoint-file steps together as goroutines. " +
	"Single agent: run_goroutines (or ctx_batch, or run_script with read_only: true). Subagent, for multi-package edits " +
	"or cross-model sweeps only: claude-code graph split worktree lanes, workflow run, or agents dispatch --mode goroutines.\n"

const dagInTurnHint = `<dag-execution tier="in-turn">` + "\n" +
	"Several single lookups ran in a row: run the remaining independent reads, searches, slices and checks as goroutines " +
	"through run_goroutines (read_only: true).\n" +
	"</dag-execution>"

// dagTurnLookups is how many single lookups in a row, with no goroutine call between, bring the in-turn hint.
const dagTurnLookups = 2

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
	hookLookupCmd = regexp.MustCompile(`^(?:rtk\s+)?(?:rg|grep|find|ls|cat|head|tail|wc|stat|jq|sed\s+-n|` +
		`git\s+(?:grep|log|show|diff|status|branch|rev-parse|merge-base)|go\s+(?:test|vet|build|list)|python3?\s+-I\s+-c|` +
		`claude-code\s+(?:graph|paths|doctor|memory\s+recall|worktree\s+status|agents\s+dashboard|gateway\s+(?:resolve|models|proxy\s+--status)))\b`)
	hookCdPrefix = regexp.MustCompile(`^cd\s+\S+\s*(?:&&|;)\s*`)
	hookDagCmd   = regexp.MustCompile(`\bclaude-code\s+(?:workflow\s+run|plan\s+run|review\s+run|graph\s+split|agents\s+dispatch)\b`)
)

var (
	dagKeywords         = []string{"in parallel", "concurrently", "dag", "goroutines", "refactor", "sweep", "implement", "migrate", "fan out", "fan-out", "audit", "evaluate", "benchmark", "across ", "wave", "lanes", "worktrees", "subagents", "followed by", " && "}
	dagExplicitTerms    = []string{"run_goroutines", "goroutines", "in parallel", "concurrently", "fan out", "fan-out"}
	dagClauseConnectors = []string{" and ", " also ", " then ", " plus ", "; "}
)

// dagGuidance returns a tier-tagged <dag-execution> block on every actionable UserPromptSubmit prompt.
func (h *handler) dagGuidance(in event.HookInput, _ string, _ []instruction.SectionID) string {
	if in.Event != event.UserPromptSubmit {
		return ""
	}
	h.resetDagTurn(in)
	tier := ComplexityTier(in.TypedPrompt())
	if tier == "" {
		return ""
	}
	body := dagBlockBody
	switch kept, up := h.pools(); {
	case kept && !up:
		body += dagColdPools
	case kept && tier != "low" && h.firstParty():
		body += offloadHint
	}
	return `<dag-execution tier="` + tier + `">` + "\n" + body + "</dag-execution>"
}

// pools reports whether the daemon keeps worker pools and whether an OpenCode server and a Pi worker are both up.
func (h *handler) pools() (kept, up bool) {
	if _, err := os.Stat(filepath.Join(h.stateDir, "coworkers")); err != nil {
		return false, false
	}
	files, _ := filepath.Glob(filepath.Join(h.stateDir, "coworkers", "*.json"))
	alive := map[route.Runner]bool{}
	for _, file := range files {
		var rec servers.ServerRuntime
		raw, err := os.ReadFile(file)
		if err == nil && json.Unmarshal(raw, &rec) == nil && rec.Status == servers.ServerUp && proc.Alive(rec.PID, rec.Start) {
			alive[route.Runner(rec.Runner)] = true
		}
		if alive[route.RunnerPi] && alive[route.RunnerServe] {
			return true, true
		}
	}
	return true, false
}

// ComplexityTier scores an actionable prompt as low, medium, or high, or empty for non-actionable prompts.
func ComplexityTier(prompt string) string {
	s := strings.Trim(stripCodeSpans(prompt), dagWhitespace)
	if strings.HasPrefix(s, "/") {
		return ""
	}
	units := 0
	for _, r := range s {
		units += utf16.RuneLen(r)
		if units >= 24 {
			break
		}
	}
	if units < 24 {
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
	if score >= 1 {
		return "low"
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
	if (connHits >= 1 && len(verbs) >= 1) || len(verbs) >= 2 {
		return 1
	}
	return 0
}

func (h *handler) dagTurnPath(in event.HookInput) string {
	dispatchID := strings.TrimSpace(os.Getenv("CLAUDE_CODE_DISPATCH_ID"))
	if strings.TrimSpace(in.SessionID) == "" && dispatchID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(windowKey(in) + "|" + dispatchID))
	return filepath.Join(h.stateDir, "instruction", "dag-turn-"+hex.EncodeToString(sum[:8]))
}

func (h *handler) resetDagTurn(in event.HookInput) {
	path := h.dagTurnPath(in)
	if path == "" {
		return
	}
	_ = withDagTurnLock(path, func() error {
		_ = os.Remove(path)
		return nil
	})
}

// preToolDagGuidance hints after each streak of dagTurnLookups single lookups; a goroutine call ends the streak.
func (h *handler) preToolDagGuidance(in event.HookInput) string {
	if in.Event != event.PreToolUse {
		return ""
	}
	dag, lookup := isHookDagCall(in), false
	if !dag {
		lookup = isHookLookupCall(in)
	}
	path := ""
	if dag || lookup {
		path = h.dagTurnPath(in)
	}
	if path == "" {
		return ""
	}
	var hint string
	_ = withDagTurnLock(path, func() error {
		if dag {
			_ = os.Remove(path)
			return nil
		}
		seen := int64(0)
		if fi, err := os.Stat(path); err == nil {
			seen = fi.Size()
		}
		if seen+1 < dagTurnLookups {
			appendDagTurn(path, ".")
			return nil
		}
		_ = os.Remove(path)
		if !sentInBatch(in) {
			hint = dagInTurnHint
		}
		return nil
	})
	return hint
}

// batchTail is how much of the transcript's end is searched for the message that sent a call.
const batchTail = 256 << 10

// transcriptRow is the part of a transcript line that tells which message sent a tool call and which calls returned.
type transcriptRow struct {
	Message struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type transcriptBlock struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
}

// sentInBatch reports a call sent beside others: its message holds several, or an earlier call has no result yet.
func sentInBatch(in event.HookInput) bool {
	path := cmp.Or(in.AgentTranscriptPath, in.TranscriptPath)
	if path == "" || in.ToolUseID == "" {
		return false
	}
	calls, pending, sender := map[string]int{}, map[string]bool{}, ""
	for line := range strings.SplitSeq(fsx.Tail(path, batchTail), "\n") {
		if !strings.Contains(line, `"tool_use`) && !strings.Contains(line, `"tool_result"`) {
			continue
		}
		var row transcriptRow
		var blocks []transcriptBlock
		if json.Unmarshal([]byte(line), &row) != nil || json.Unmarshal(row.Message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			switch block.Type {
			case "tool_use":
				calls[row.Message.ID]++
				pending[block.ID] = true
				if block.ID == in.ToolUseID {
					sender = row.Message.ID
				}
			case "tool_result":
				delete(pending, block.ToolUseID)
			}
		}
	}
	delete(pending, in.ToolUseID)
	if sender == "" {
		return len(pending) > 0
	}
	return calls[sender] > 1
}

func withDagTurnLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsx.WithFileLock(path+".lock", fn)
}

func appendDagTurn(path, mark string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
			return
		}
	}
	defer func() { _ = f.Close() }()
	_, _ = f.WriteString(mark)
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
	base := hookToolBase(in.ToolName)
	if base == "call_mcp_tool" {
		for _, k := range []string{"ToolName", "tool_name"} {
			if name, ok := in.ToolInput[k].(string); ok && strings.TrimSpace(name) != "" {
				base = hookToolBase(name)
				break
			}
		}
	}
	switch base {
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
		cmd = strings.TrimSpace(cmd)
		for loc := hookCdPrefix.FindStringIndex(cmd); loc != nil; loc = hookCdPrefix.FindStringIndex(cmd) {
			cmd = cmd[loc[1]:]
		}
		chained := strings.ContainsAny(cmd, ";\n") || strings.Contains(cmd, "&&")
		return !chained && !hookDagCmd.MatchString(cmd) && hookLookupCmd.MatchString(cmd)
	}
	return false
}
