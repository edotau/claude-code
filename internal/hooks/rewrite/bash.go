// Package rewrite implements the PreToolUse Bash command rewriter hook on top of tools/shellwrap.
package rewrite

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// ModuleName identifies the Bash rewrite hook module.
const ModuleName = "rewrite"

const codemodeEnv = "CODEMODE"

// Options configures the Bash PreToolUse rewrite handler.
type Options struct {
	StateDir string // state root for session codemode files; defaults to paths.StateDir()
	CodeMode string // optional explicit CODEMODE override ("off", "on", "only")
}

type handler struct {
	stateDir string
	codeMode string
}

// New constructs the PreToolUse Bash command rewrite handler.
func New(opts Options) event.HookHandler {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	return &handler{
		stateDir: stateDir,
		codeMode: strings.TrimSpace(opts.CodeMode),
	}
}

func (h *handler) Name() string {
	return ModuleName
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PreToolUse}
}

// Handle inspects Bash tool calls and rewrites commands when shellwrap selects a wrapped or stripped form.
func (h *handler) Handle(_ context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if in.Event != "" && in.Event != event.PreToolUse {
		return allow, nil
	}
	if !isBashTool(in.ToolName) {
		return allow, nil
	}
	cmd := extractCommand(in.ToolInput)
	if strings.TrimSpace(cmd) == "" {
		return allow, nil
	}
	rewritten, note, ok := RewriteLine(cmd, h.isCodeMode(in.SessionID))
	if !ok {
		return allow, nil
	}
	return event.HookDecision{
		Action:        event.ActionRewrite,
		UpdatedInput:  map[string]any{"command": rewritten},
		SystemMessage: note,
		Module:        ModuleName,
	}, nil
}

// DecideLine evaluates a shell command line using shellwrap rules, S3 passthroughs, and CODEMODE state.
func DecideLine(line string, codeMode bool) shellwrap.Outcome {
	return shellwrap.Decide(shellwrap.Call{
		Line:     line,
		CodeMode: codeMode,
	})
}

// RewriteLine returns the rewritten command line, a concise note, and whether a rewrite occurred.
func RewriteLine(line string, codeMode bool) (string, string, bool) {
	out := DecideLine(line, codeMode)
	if out.Line == "" || out.Line == line {
		return line, "", false
	}
	switch out.Verdict {
	case shellwrap.VerdictWrapped:
		return out.Line, formatWrapNote(out), true
	case shellwrap.VerdictStripped:
		return out.Line, "rewrite: stripped rtk prefix under CODEMODE", true
	default:
		return line, "", false
	}
}

func formatWrapNote(out shellwrap.Outcome) string {
	for _, s := range out.Steps {
		if s.Verdict == shellwrap.VerdictWrapped && s.Rule != "" {
			return fmt.Sprintf("rewrite: wrapped %s with rtk (%s)", s.Tool, s.Rule)
		}
	}
	return "rewrite: wrapped command with rtk"
}

func isBashTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "run_command":
		return true
	default:
		return false
	}
}

func extractCommand(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	if cmd, ok := input["command"].(string); ok {
		return cmd
	}
	if cmd, ok := input["cmd"].(string); ok {
		return cmd
	}
	return ""
}

func (h *handler) isCodeMode(sessionID string) bool {
	if mode, ok := parseCodeMode(h.codeMode); ok {
		return mode
	}
	if mode, ok := h.sessionCodeMode(sessionID); ok {
		return mode
	}
	return shellwrap.CodeModeOn(os.Getenv(codemodeEnv))
}

func (h *handler) sessionCodeMode(sessionID string) (bool, bool) {
	slug := safeSessionSlug(sessionID)
	if slug == "" || h.stateDir == "" {
		return false, false
	}
	dirs := []string{
		filepath.Join(h.stateDir, "shellwrap", "sessions"),
		filepath.Join(h.stateDir, "rtkwrap", "sessions"),
		filepath.Join(h.stateDir, "harness", "rtkwrap", "sessions"),
	}
	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, slug))
		if err != nil {
			continue
		}
		if mode, ok := decodeSessionMode(raw); ok {
			return mode, true
		}
	}
	return false, false
}

func decodeSessionMode(raw []byte) (bool, bool) {
	var doc struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(raw, &doc) == nil && doc.Mode != "" {
		return parseCodeMode(doc.Mode)
	}
	return parseCodeMode(string(raw))
}

func parseCodeMode(v string) (bool, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(v))
	if trimmed == "" {
		return false, false
	}
	if trimmed == "off" || trimmed == "0" || trimmed == "false" {
		return false, true
	}
	if shellwrap.CodeModeOn(trimmed) {
		return true, true
	}
	return false, false
}

func safeSessionSlug(sessionID string) string {
	s := strings.TrimSpace(sessionID)
	if s == "" || s == "." || s == ".." {
		return ""
	}
	if strings.ContainsAny(s, `/\`) {
		return ""
	}
	return s
}
