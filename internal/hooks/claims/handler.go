// Package claims reports live file ownership overlaps and queued lanes without reserving or refusing work.
package claims

import (
	"context"
	"errors"
	"os"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/flow/coord"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Options lets hosted callers supply their shared store and long-lived session owner, not a short-lived hook PID.
type Options struct {
	Store    *coord.Store
	StateDir string
	RepoRoot string
	OwnerPID int
}

type handler struct {
	store      *coord.Store
	root       string
	ownerPID   int
	ownerStart string
	ownerErr   error
}

// New defaults the owner to the invoking parent process; hosted runtimes should supply OwnerPID explicitly.
func New(opts Options) event.HookHandler {
	store := opts.Store
	if store == nil {
		state := opts.StateDir
		if state == "" {
			state = paths.StateDir()
		}
		store = coord.NewStore(state)
	}
	pid := opts.OwnerPID
	if pid <= 0 {
		pid = os.Getppid()
	}
	start, err := proc.StartTime(pid)
	if pid <= 1 {
		err = errors.New("no session owner PID; supply OwnerPID for this runtime")
	}
	return &handler{store: store, root: opts.RepoRoot, ownerPID: pid, ownerStart: start, ownerErr: err}
}

func (h *handler) Name() string { return "claims" }

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PreToolUse, event.PostToolUse, event.UserPromptSubmit}
}

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	if ctx.Err() != nil {
		return decision, nil
	}
	var note string
	switch in.Event {
	case event.PreToolUse:
		if in.ToolName == "Edit" || in.ToolName == "Write" {
			note = h.claim(in)
		}
	case event.PostToolUse:
		if in.ToolName == "Bash" {
			note = h.queue(ctx, in)
		}
	case event.UserPromptSubmit:
		note = h.queue(ctx, in)
	}
	if note != "" {
		decision.Action, decision.AdditionalContext = event.ActionContext, note
	}
	return decision, nil
}
