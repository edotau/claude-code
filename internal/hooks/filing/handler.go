// Package filing reports plan naming and index diagnostics after edits; it never files or rewrites documents.
package filing

import (
	"context"
	"fmt"
	"maps"
	"sync"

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
	opts  Options
	once  sync.Once
	root  string
	plans paths.PlansPaths
	err   error
}

// New captures plan options lazily; repository and plans resolution run only on file edits.
func New(opts Options) event.HookHandler {
	opts.VaultEnv = maps.Clone(opts.VaultEnv)
	return &handler{opts: opts}
}

func (h *handler) ensureConfig() {
	h.once.Do(func() {
		if h.opts.RepoRoot == "" {
			h.root, h.err = paths.RepoRoot("")
		} else {
			h.root, h.err = fsx.Canonical(h.opts.RepoRoot)
		}
		h.plans = paths.ResolvePlans(h.root, h.opts.PlansDir, h.opts.DraftsDir, h.opts.VaultEnv)
	})
}

func (h *handler) Name() string { return "filing" }

func (h *handler) Concurrent() bool { return true }

func (h *handler) Events() []event.HookEvent { return []event.HookEvent{event.PostToolUse} }

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	if in.Event != event.PostToolUse || !in.IsWrite() {
		return decision, nil
	}
	h.ensureConfig()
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
