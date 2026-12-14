// Package spawn adds dispatch context and reports handback formatting without restricting a turn.
package spawn

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const spawnJevTimeout = 1200 * time.Millisecond

// Options keeps recall optional so the hook does not open a memory store on its own.
type Options struct {
	Logger   *slog.Logger
	StateDir string // optional state root for machine-local jev.json opt-in
	Recall   func(context.Context, event.HookInput) (string, error)
	Jev      *jev.Client // optional loopback Open-Jev client for SubagentStop handback verification; nil disables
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
	jc := opts.Jev
	if jc == nil && strings.TrimSpace(opts.StateDir) != "" {
		jc = openSpawnJev(strings.TrimSpace(opts.StateDir))
	}
	return &handler{logger: logger, recall: opts.Recall, jev: jc}
}

func openSpawnJev(stateDir string) *jev.Client {
	opt, ok := proc.ReadJevOptIn(stateDir)
	if !ok || !opt.HasModule("spawn") {
		return nil
	}
	client, err := jev.NewClient(opt.Endpoint, spawnJevTimeout)
	if err != nil {
		return nil
	}
	return client.WithSkip(func() error {
		if _, active, reason := proc.JevGuard(stateDir, "spawn"); !active {
			return errors.New("jev: " + reason)
		}
		return nil
	})
}

func (h *handler) Name() string { return "spawn" }

func (h *handler) Concurrent() bool { return true }

func (h *handler) Budget(ev event.HookEvent) time.Duration {
	switch {
	case h.jev != nil && ev == event.SubagentStop:
		return spawnJevTimeout + 200*time.Millisecond
	case ev == event.Stop || ev == event.SessionEnd:
		return shellTableWait + 500*time.Millisecond
	}
	return 0
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.SubagentStart, event.SubagentStop, event.Stop, event.SessionEnd}
}

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	switch in.Event {
	case event.SubagentStart:
		decision.AdditionalContext = h.dispatchContext(ctx, in)
	case event.SubagentStop:
		decision.AdditionalContext = h.handback(ctx, in)
	case event.Stop:
		decision.AdditionalContext = h.handback(ctx, in)
		decision.SystemMessage = shellReport(toolShells(ctx))
	case event.SessionEnd:
		reapShells(toolShells(ctx), h.logger)
	}
	switch {
	case decision.AdditionalContext != "":
		decision.Action = event.ActionContext
	case decision.SystemMessage != "":
		decision.Action = event.ActionNotify
	}
	return decision, nil
}
