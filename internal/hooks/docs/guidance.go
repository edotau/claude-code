package docs

import (
	"os"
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
	hits, err := instruction.QueryPrompt(paths.ConfigDir(), guidanceCWD(in), p, seen)
	if err != nil || len(hits) == 0 {
		return core.Result{}
	}
	return emitFreshGuidance(in.SessionID, hits)
}

// GuidancePath injects unseen path-scoped guidance when an agent edits a file whose glob rule wasn't sent yet.
func GuidancePath(in *core.Input) core.Result {
	if in == nil {
		return core.Result{}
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
	hits, err := instruction.QueryPath(paths.ConfigDir(), cwd, []string{fp}, seen)
	if err != nil {
		return core.Result{}
	}
	if len(seen) > 0 { // a path match on a section already injected marks it used, outside the fresh budget
		skip := map[string]bool{}
		for _, h := range hits {
			skip[h.Key()] = true
		}
		all, _ := instruction.QueryPath(paths.ConfigDir(), cwd, []string{fp}, skip)
		var used []instruction.Hit
		for _, h := range all {
			if seen[h.Key()] {
				used = append(used, h)
			}
		}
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
	var fresh []instruction.Hit
	for _, h := range hits {
		if sessionID != "" {
			if first, err := core.SeenAdd(guidanceSeenKind, sessionID, h.Key()); err == nil && !first {
				continue
			}
		}
		fresh = append(fresh, h)
	}
	if len(fresh) == 0 {
		return core.Result{}
	}
	instruction.LogHits("inject", sessionID, "", fresh)
	return core.Result{Context: strings.TrimLeft(instruction.FormatGuidance(fresh), "\n")}
}
