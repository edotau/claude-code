package docs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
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
	hits, err := instruction.QueryPrompt(paths.ConfigDir(), cwd, p, workingFiles(cwd), seen)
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
	if m, _, err := instruction.LoadManifest(paths.ConfigDir()); err == nil && in.Agent() == core.AgentClaude {
		hits = slices.DeleteFunc(hits, func(h instruction.Hit) bool { return m.Native(h.File) }) // already loaded natively
	}
	if len(seen) > 0 { // a path match on a section already injected marks it used, outside the fresh budget
		used, _ := instruction.QueryPathUsed(paths.ConfigDir(), cwd, []string{fp}, seen)
		instruction.LogHits("used", in.SessionID, "path", used)
	}
	return emitFreshGuidance(in.SessionID, hits)
}

// workingFiles lists up to 50 dirty files under dir (rev-parse only when dirty); any failure yields none.
func workingFiles(dir string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	fields, err := proc.GitNUL(ctx, dir, "status", "--porcelain", "-z", "--no-renames", "-uall", "--", ".")
	if err != nil {
		return nil
	}
	if len(fields) == 0 {
		return nil
	}
	top, ok, err := proc.Git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || !ok || len(top) == 0 {
		return nil
	}
	var out []string
	for _, f := range fields {
		if len(f) > 3 { // porcelain paths are relative to the repository root
			out = append(out, filepath.Join(top[0], filepath.FromSlash(f[3:])))
		}
		if len(out) == 50 {
			break
		}
	}
	return out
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
