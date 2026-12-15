// Package quality formats and lints edited files on PostToolUse (queuing busy/slow files for Stop) and checks plans.
package quality

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// ModuleName is the hook module's registered name.
const ModuleName = "quality"

// stopBudget bounds the Stop formatter; editFormatBudget bounds immediate PostToolUse formatting.
const (
	stopBudget       = 10 * time.Second
	editFormatBudget = 1500 * time.Millisecond
)

// Options names the state root (empty means paths.StateDir()), hook agent dialect, and repo/plan overrides.
type Options struct {
	StateDir  string
	Agent     string
	RepoRoot  string
	PlansDir  string
	DraftsDir string
	VaultEnv  map[string]string
}

type handler struct {
	stateDir string
	agent    string
	opts     Options
	once     sync.Once
	root     string
	plans    paths.PlansPaths
	rules    graph.Rules
	hasRules bool
	err      error
}

// New builds the quality module; it only reports or rewrites files and never blocks.
func New(opts Options) event.HookHandler {
	opts.VaultEnv = maps.Clone(opts.VaultEnv)
	agent := strings.TrimSpace(opts.Agent)
	if agent == "" {
		agent = strings.TrimSpace(os.Getenv("CLAUDE_CODE_HOOK_AGENT"))
	}
	return &handler{stateDir: opts.StateDir, agent: agent, opts: opts}
}

// ensureConfig resolves the repository and the plans directories once, on the first edit, never at construction.
func (h *handler) ensureConfig() {
	h.once.Do(func() {
		if h.opts.RepoRoot == "" {
			h.root, h.err = paths.RepoRoot("")
		} else {
			h.root, h.err = fsx.Canonical(h.opts.RepoRoot)
		}
		h.plans = paths.ResolvePlans(h.root, h.opts.PlansDir, h.opts.DraftsDir, h.opts.VaultEnv)
		if h.err == nil && h.root != "" {
			h.rules, h.hasRules = loadRepoRules(h.root)
		}
	})
}

func loadRepoRules(root string) (graph.Rules, bool) {
	for _, cand := range []string{"layers.toml", filepath.Join("internal", "assets", "layers.toml")} {
		p := filepath.Join(root, cand)
		if _, err := os.Stat(p); err == nil {
			if r, lerr := layers.LoadFile(p); lerr == nil {
				return r, true
			}
		}
	}
	return graph.Rules{}, false
}

func (h *handler) Name() string { return ModuleName }

func (h *handler) Concurrent() bool { return true }

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.SessionStart, event.PostToolUse, event.PostToolUseFailure, event.Stop}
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
	case event.SessionStart:
		return h.backlog(allow), nil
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

// afterEdit formats written files immediately (queuing busy/slow files for Stop), then reports lint and plan notes.
func (h *handler) afterEdit(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	if !in.IsWrite() {
		return allow, nil
	}
	h.ensureConfig()
	files := editedPaths(in, h.root)
	if len(files) == 0 {
		return allow, nil
	}
	notes, planNotes := h.prepareEditedFiles(in, files)
	fctx, cancel := context.WithTimeout(ctx, editFormatBudget)
	polish := analyze.PolishFilesFor(fctx, files, strings.EqualFold(h.agent, "opencode"))
	cancel()
	for _, f := range polish.Format.Pending {
		if err := h.enqueue(in.SessionID, f); err != nil {
			return allow, err
		}
	}
	for _, f := range polish.Format.Formatted {
		notes = append(notes, "formatted "+f)
	}
	notes = append(notes, h.formatFindings(in.SessionID, polish.Findings)...)
	for _, file := range files {
		notes = append(notes, h.extraEditNotes(file)...)
		h.recordSurfaceTouch(in.SessionID, file)
	}
	notes = append(notes, h.checkDocSweepEdit(ctx, in.SessionID, files)...)
	notes = append(notes, planNotes...)
	if len(notes) == 0 {
		return allow, nil
	}
	allow.Action, allow.AdditionalContext = event.ActionContext, strings.Join(notes, "\n")
	return allow, nil
}

func (h *handler) prepareEditedFiles(in event.HookInput, files []string) (notes, planNotes []string) {
	testChecked := false
	if h.err != nil {
		planNotes = append(planNotes, fmt.Sprintf("Plan filing advisory: configuration unavailable: %v; edit is unaffected.", h.err))
	}
	for i, file := range files {
		if h.err == nil {
			var note string
			note, files[i] = h.check(file)
			file = files[i]
			if note != "" {
				planNotes = append(planNotes, note)
			}
		}
		if !testChecked && analyze.TestSource(file) {
			testChecked = true
			if note := testEditNote(in); note != "" {
				notes = append(notes, note)
			}
		}
	}
	return notes, planNotes
}

func testEditNote(in event.HookInput) string {
	write, ok := in.ToolWrite()
	if !ok || write.Whole {
		return ""
	}
	remaining := 128 << 10
	for _, edit := range write.Edits {
		remaining -= len(edit.Old) + len(edit.New)
		if remaining < 0 {
			break
		}
		before, oldSkips := analyze.TestSignals(edit.Old)
		after, newSkips := analyze.TestSignals(edit.New)
		if before > after || newSkips > oldSkips {
			return "Test coverage advisory: fewer checks or additional skips in this edit. Verify replacement coverage."
		}
	}
	return ""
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
