// Package filing reports plan naming and index diagnostics after edits; it never files or rewrites documents.
package filing

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Options supplies the session's repository and optional flag/vault overrides to the single plans resolver.
type Options struct {
	RepoRoot  string
	PlansDir  string
	DraftsDir string
	VaultEnv  map[string]string
}

type handler struct {
	root  string
	plans paths.PlansPaths
	err   error
}

// New snapshots plan configuration for this session; an empty RepoRoot uses the current checkout.
func New(opts Options) event.HookHandler {
	root, err := fsx.Canonical(opts.RepoRoot)
	if opts.RepoRoot == "" {
		root, err = paths.RepoRoot("")
	}
	return &handler{root: root, err: err,
		plans: paths.ResolvePlans(root, opts.PlansDir, opts.DraftsDir, opts.VaultEnv)}
}

func (h *handler) Name() string { return "filing" }

func (h *handler) Events() []event.HookEvent { return []event.HookEvent{event.PostToolUse} }

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	if in.Event != event.PostToolUse || (in.ToolName != "Write" && in.ToolName != "Edit") {
		return decision, nil
	}
	file := editedPath(in, h.root)
	if file == "" {
		return decision, nil
	}
	var note string
	if h.err != nil {
		note = fmt.Sprintf("Plan filing advisory: configuration unavailable: %v; edit is unaffected.", h.err)
	} else if ctx.Err() == nil {
		note = h.check(file)
	}
	if note != "" {
		decision.Action, decision.AdditionalContext = event.ActionContext, note
	}
	return decision, nil
}
