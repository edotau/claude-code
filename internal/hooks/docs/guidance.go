package docs

import (
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const guidanceSeenKind = "guidance/seen"

// StripGuidance strips an appended <system-guidance> block for task matching without extra imports.
func StripGuidance(prompt string) string { return instruction.StripGuidance(prompt) }

// GuidanceRecall injects dense unseen guidance sections matching the user's prompt (advisory only).
func GuidanceRecall(in *core.Input) core.Result {
	if in == nil || core.AutomatedDelivery(in.Prompt) {
		return core.Result{}
	}
	p := strings.TrimSpace(in.Prompt)
	if p == "" || strings.HasPrefix(p, "/") {
		return core.Result{}
	}
	seen := readGuidanceSeen(in.SessionID)
	cwd := guidanceCWD(in)
	hits, err := instruction.QueryPrompt(paths.ConfigDir(), cwd, p, nil, seen) // path rules arrive at the edit (guidance-path)
	if err != nil || len(hits) == 0 {
		return core.Result{}
	}
	return emitFreshGuidance(in.SessionID, hits)
}

// GuidancePath injects unseen guidance for an edit (path globs) or a shell command (manifest triggers); advisory only.
func GuidancePath(in *core.Input) core.Result {
	if in == nil {
		return core.Result{}
	}
	if cmd := strings.TrimSpace(in.Nested("tool_input", "command")); cmd != "" { // Bash: a manifest trigger, never a path
		hits, err := instruction.QueryCommand(paths.ConfigDir(), guidanceCWD(in), cmd, readGuidanceSeen(in.SessionID))
		if err != nil {
			return core.Result{}
		}
		return emitFreshGuidance(in.SessionID, hits)
	}
	fp := strings.TrimSpace(in.Nested("tool_input", "file_path"))
	if fp == "" {
		fp = strings.TrimSpace(in.Nested("tool_input", "path"))
	}
	if fp == "" {
		return core.Result{}
	}
	cwd := guidanceCWD(in)
	seen := readGuidanceSeen(in.SessionID)
	skipNative := in.Agent() == core.AgentClaude // Claude Code already loads native sources itself
	hits, err := instruction.QueryPath(paths.ConfigDir(), cwd, []string{fp}, seen, skipNative)
	if err != nil {
		return core.Result{}
	}
	if len(seen) > 0 { // a path match on a section already injected marks it used, outside the fresh budget
		used, _ := instruction.QueryPathUsed(paths.ConfigDir(), cwd, []string{fp}, seen)
		instruction.LogHits("used", in.SessionID, "path", used)
	}
	return emitFreshGuidance(in.SessionID, hits)
}

func guidanceCWD(in *core.Input) string {
	if in != nil && in.CWD != "" {
		return in.CWD
	}
	cwd, _ := os.Getwd()
	return cwd
}

func readGuidanceSeen(sessionID string) map[string]bool {
	if sessionID == "" {
		return nil
	}
	raw, err := os.ReadFile(core.SeenFile(guidanceSeenKind, sessionID))
	if err != nil || len(raw) == 0 {
		return nil
	}
	out := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if k := strings.TrimSpace(line); k != "" {
			out[k] = true
		}
	}
	return out
}

func emitFreshGuidance(sessionID string, hits []instruction.Hit) core.Result {
	fresh := hits
	if sessionID != "" && len(hits) > 0 {
		keys := make([]string, len(hits))
		for i, h := range hits {
			keys[i] = h.Key()
		}
		if added, err := core.SeenAddAll(guidanceSeenKind, sessionID, keys); err == nil { // on an error all are sent
			fresh = nil
			for _, h := range hits { // each new key is sent once, at its first hit
				if i := slices.Index(added, h.Key()); i >= 0 {
					fresh, added = append(fresh, h), slices.Delete(added, i, i+1)
				}
			}
		}
	}
	if len(fresh) == 0 {
		return core.Result{}
	}
	instruction.LogHits("inject", sessionID, "", fresh)
	return core.Result{Context: strings.TrimLeft(instruction.FormatGuidance(fresh), "\n")}
}
