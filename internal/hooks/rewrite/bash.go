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
	"github.com/edotau/claude-code/internal/tools/instruction"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// ModuleName identifies the Bash rewrite hook module.
const ModuleName = "rewrite"

// Options configures the PreToolUse rewrite handler; empty StateDir and ConfigDir default to the paths package.
type Options struct {
	StateDir  string
	ConfigDir string
	CodeMode  string
}

type handler struct {
	stateDir  string
	configDir string
	codeMode  string
}

// New constructs the PreToolUse rewrite handler.
func New(opts Options) event.HookHandler {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		configDir = paths.ConfigDir()
	}
	return &handler{
		stateDir:  stateDir,
		configDir: configDir,
		codeMode:  strings.TrimSpace(opts.CodeMode),
	}
}

func (h *handler) Name() string {
	return ModuleName
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PreToolUse}
}

// Handle inspects Bash and Agent tool calls and rewrites commands, timeouts, or subagent descriptions.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if in.Event != "" && in.Event != event.PreToolUse {
		return allow, nil
	}
	if in.IsAgent() {
		return h.handleAgent(ctx, in), nil
	}
	if !in.IsBash() {
		return allow, nil
	}
	cmd, key := in.ToolCommand()
	if strings.TrimSpace(cmd) == "" {
		return allow, nil
	}
	return h.handleBash(in, cmd, key), nil
}

func (h *handler) handleBash(in event.HookInput, cmd, key string) event.HookDecision {
	codeMode := h.isCodeMode(in.SessionID)
	baseCmd, zshNote, zshOK := cmd, "", false
	if in.PermissionMode != "auto" {
		baseCmd, zshNote, zshOK = rewriteZshWrapper(cmd, codeMode)
	}
	rewritten, note, ok := RewriteLine(baseCmd, codeMode)
	if zshOK && !ok {
		rewritten, note, ok = baseCmd, zshNote, true
	} else if zshOK && ok {
		note = zshNote + "; " + note
	}
	plan := planTimeout(in, cmd)
	if ok && in.PermissionMode == "auto" {
		h.addAutoBashAdvice(in, note, &plan)
		ok, note = false, ""
	}
	if extra := h.adviseBashRules(in, cmd, zshOK); extra != "" {
		plan.Advice = strings.TrimSpace(plan.Advice + "\n" + extra)
	}
	if !ok && !plan.Set && plan.Advice == "" {
		return event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	}
	return buildBashDecision(key, rewritten, note, ok, plan)
}

func buildBashDecision(key, rewritten, note string, ok bool, plan timeoutPlan) event.HookDecision {
	dec := event.HookDecision{Action: event.ActionAllow, Module: ModuleName, SystemMessage: note}
	if ok || plan.Set {
		dec.Action = event.ActionRewrite
		dec.UpdatedInput = map[string]any{}
	}
	if ok {
		dec.UpdatedInput[key] = rewritten
	}
	if plan.Set {
		dec.UpdatedInput["timeout"] = plan.Want.Milliseconds()
		if !ok {
			dec.SystemMessage = fmt.Sprintf("rewrite: raised Bash timeout to %d ms for agents dispatch/wait", plan.Want.Milliseconds())
		}
	}
	if plan.Advice != "" {
		dec.AdditionalContext = plan.Advice
		if !ok && !plan.Set {
			dec.Action = event.ActionContext
		}
	}
	return dec
}

// CompactEnv turns on rewriting a Claude Code Bash call before it runs; a changed call voids auto mode's review of it.
const CompactEnv = "CLAUDE_CODE_RTK_REWRITE"

// CompactOn reports whether the caller asked for that rewrite; it is off unless the variable says on.
func CompactOn(getenv func(string) string) bool {
	on, set := parseCodeMode(getenv(CompactEnv))
	return on && set
}

// CompactCommand returns the rtk form of a Bash PreToolUse payload's command, or "" when it runs as written.
func CompactCommand(in event.HookInput, opts Options) string {
	if !in.IsBash() {
		return ""
	}
	cmd, _ := in.ToolCommand()
	if strings.TrimSpace(cmd) == "" {
		return ""
	}
	h, ok := New(opts).(*handler)
	if !ok {
		return ""
	}
	out, _, changed := RewriteLine(cmd, h.isCodeMode(in.SessionID))
	if !changed {
		return ""
	}
	return out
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

func (h *handler) claimAdvice(in event.HookInput, key string) bool {
	return instruction.ClaimAdvice(h.stateDir, instruction.WindowKey(in.SessionID, in.AgentID, in.CWD), key)
}

func (h *handler) addAutoBashAdvice(in event.HookInput, note string, plan *timeoutPlan) {
	key := "rewrite:bash-wrap"
	if strings.HasPrefix(note, "rewrite: stripped ") {
		key = "rewrite:bash-strip"
	}
	if !h.claimAdvice(in, key) {
		return
	}
	form := strings.TrimPrefix(note, "rewrite: wrapped ")
	plan.Advice = strings.TrimSpace("rewrite: not applied, auto mode runs the call as sent; compact form: " + form + "\n" + plan.Advice)
}

func (h *handler) isCodeMode(sessionID string) bool {
	if mode, ok := parseCodeMode(h.codeMode); ok {
		return mode
	}
	if mode, ok := h.sessionCodeMode(sessionID); ok {
		return mode
	}
	return shellwrap.EnvCodeModeOn(os.Getenv)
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
