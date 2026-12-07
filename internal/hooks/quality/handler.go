// Package quality reports lint after edits, formats edited files at Stop, and explains grep exit 1 as no match.
package quality

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ModuleName is the hook module's registered name.
const ModuleName = "quality"

// stopBudget bounds the Stop formatter; every other event keeps the engine default.
const stopBudget = 10 * time.Second

// Options selects where the per-session edited-file lists live; empty StateDir means paths.StateDir().
type Options struct {
	StateDir string
}

type handler struct {
	stateDir string
}

// New builds the quality module; it only reports or rewrites files and never blocks.
func New(opts Options) event.HookHandler {
	return &handler{stateDir: opts.StateDir}
}

func (h *handler) Name() string { return ModuleName }

func (h *handler) Concurrent() bool { return true }

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PostToolUse, event.PostToolUseFailure, event.Stop}
}

// Budget lets the engine give the Stop formatter 10 s; 0 keeps the engine default.
func (h *handler) Budget(ev event.HookEvent) time.Duration {
	if ev == event.Stop {
		return stopBudget
	}
	return 0
}

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if ctx.Err() != nil {
		return allow, nil
	}
	switch in.Event {
	case event.PostToolUse:
		return h.afterEdit(ctx, in, allow)
	case event.PostToolUseFailure:
		return grepNote(in, allow), nil
	case event.Stop:
		return h.formatStop(ctx, in, allow)
	default:
		return allow, nil
	}
}

func (h *handler) afterEdit(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	if !isEditTool(in.ToolName) {
		return allow, nil
	}
	file := editedPath(in)
	if file == "" {
		return allow, nil
	}
	if err := fsx.AppendLine(h.listPath(in.SessionID), []byte(file), 0o644); err != nil {
		return allow, err
	}
	lines := h.lint(ctx, in.SessionID, file)
	if len(lines) == 0 {
		return allow, nil
	}
	allow.Action, allow.AdditionalContext = event.ActionContext, strings.Join(lines, "\n")
	return allow, nil
}

func isEditTool(name string) bool {
	switch name {
	case "Write", "Edit", "MultiEdit":
		return true
	}
	return false
}

func editedPath(in event.HookInput) string {
	file := in.ToolPath()
	if file == "" {
		return ""
	}
	if !filepath.IsAbs(file) {
		if in.CWD == "" {
			return ""
		}
		file = filepath.Join(in.CWD, file)
	}
	return filepath.Clean(file)
}

func (h *handler) stateRoot() string {
	if h.stateDir != "" {
		return h.stateDir
	}
	return paths.StateDir()
}

// sessionSlug keeps a session id usable as one file name; no exported helper exists below the hooks layer.
func sessionSlug(id string) string {
	s := strings.TrimSpace(id)
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
		return "unknown"
	}
	return s
}

func (h *handler) listPath(session string) string {
	return filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".files")
}

// missing returns a note the first time a session finds tool absent, and "" afterwards.
func (h *handler) missing(session, tool string) string {
	marker := filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".missing-"+tool)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return ""
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return ""
	}
	_ = f.Close()
	return tool + " is not installed; the quality hook skips its checks and formatting for it."
}

// rawError reads the payload's top-level error string; HookInput has no field for it.
func rawError(raw []byte) string {
	var p struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return p.Error
}
