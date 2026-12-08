// Package spawn adds dispatch context and reports handback formatting without restricting a turn.
package spawn

import (
	"context"
	"log/slog"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/jev"
)

// Options keeps recall optional so the hook does not open a memory store on its own.
type Options struct {
	Logger *slog.Logger
	Recall func(context.Context, event.HookInput) (string, error)
	Jev    *jev.Client // optional loopback Open-Jev client for SubagentStop handback verification; nil disables
}

type handler struct {
	logger *slog.Logger
	recall func(context.Context, event.HookInput) (string, error)
	jev    *jev.Client
}

// New constructs an advisory module; registration belongs to the caller.
func New(opts Options) event.HookHandler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &handler{logger: logger, recall: opts.Recall, jev: opts.Jev}
}

func (h *handler) Name() string { return "spawn" }

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.SubagentStart, event.SubagentStop, event.Stop}
}

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	switch in.Event {
	case event.SubagentStart:
		decision.AdditionalContext = h.dispatchContext(ctx, in)
	case event.SubagentStop, event.Stop:
		decision.AdditionalContext = h.handback(ctx, in)
	}
	if decision.AdditionalContext != "" {
		decision.Action = event.ActionContext
	}
	return decision, nil
}
