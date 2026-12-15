// Package claims reports live file ownership overlaps and queued lanes without reserving or refusing work.
package claims

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Options lets hosted callers supply their shared store and long-lived session owner, not a short-lived hook PID.
type Options struct {
	Store    *coord.Store
	StateDir string
	RepoRoot string
	OwnerPID int
	Agent    string
}

type handler struct {
	store      *coord.Store
	stateDir   string
	root       string
	ownerPID   int
	agent      string
	ownerOnce  sync.Once
	ownerStart string
	ownerErr   error
}

// New defaults the owner to the invoking parent process; hosted runtimes should supply OwnerPID explicitly.
func New(opts Options) event.HookHandler {
	state := opts.StateDir
	if state == "" {
		state = paths.StateDir()
	}
	store := opts.Store
	if store == nil {
		store = coord.NewStore(state)
	}
	pid := opts.OwnerPID
	if pid <= 0 {
		pid = os.Getppid()
	}
	agent := strings.TrimSpace(opts.Agent)
	if agent == "" {
		agent = strings.TrimSpace(os.Getenv("CLAUDE_CODE_HOOK_AGENT"))
	}
	if agent == "" {
		agent = "claude"
	}
	return &handler{store: store, stateDir: state, root: opts.RepoRoot, ownerPID: pid, agent: agent}
}

func (h *handler) ensureOwner() (string, error) {
	h.ownerOnce.Do(func() {
		if h.ownerPID <= 1 {
			h.ownerErr = errors.New("no session owner PID; supply OwnerPID for this runtime")
			return
		}
		h.ownerStart, h.ownerErr = proc.StartTime(h.ownerPID)
	})
	return h.ownerStart, h.ownerErr
}

func (h *handler) Name() string { return "claims" }

func (h *handler) Concurrent() bool { return true }

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PreToolUse, event.PostToolUse, event.UserPromptSubmit}
}

func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	decision := event.HookDecision{Action: event.ActionAllow, Module: h.Name()}
	if ctx.Err() != nil {
		return decision, nil
	}
	var parts []string
	switch in.Event {
	case event.PreToolUse:
		if in.IsWrite() {
			if note := h.claim(in); note != "" {
				parts = append(parts, note)
			}
		}
	case event.PostToolUse:
		if in.IsBash() {
			if note := h.queue(ctx, in); note != "" {
				parts = append(parts, note)
			}
		}
		if note := h.inbox(in); note != "" {
			parts = append(parts, note)
		}
		if note := h.finished(in); note != "" {
			parts = append(parts, note)
		}
		if note := h.stranded(in); note != "" {
			parts = append(parts, note)
		}
	case event.UserPromptSubmit:
		if in.InvocationNum == nil || *in.InvocationNum == 0 {
			if note := h.queue(ctx, in); note != "" {
				parts = append(parts, note)
			}
		}
		if note := h.inbox(in); note != "" {
			parts = append(parts, note)
		}
		if note := h.finished(in); note != "" {
			parts = append(parts, note)
		}
		if note := h.stranded(in); note != "" {
			parts = append(parts, note)
		}
	}
	if len(parts) > 0 {
		decision.Action, decision.AdditionalContext = event.ActionContext, strings.Join(parts, "\n")
	}
	return decision, nil
}

// inbox formats unread peer messages; gemini PostToolUse drops AdditionalContext, so its cursor is left unconsumed.
func (h *handler) inbox(in event.HookInput) string {
	if h.store == nil || h.agent == "" || (h.agent == "gemini" && in.Event == event.PostToolUse) {
		return ""
	}
	msgs, err := h.store.UnreadFor(h.agent, in.SessionID)
	if msgs = slices.DeleteFunc(msgs, roomFYI); err != nil || len(msgs) == 0 {
		return ""
	}
	return formatPeerMessages(h.agent, msgs)
}

// finished names the main session's background dispatches that ended since its last tool call or prompt.
func (h *handler) finished(in event.HookInput) string {
	if in.AgentID != "" || (h.agent == "gemini" && in.Event == event.PostToolUse) {
		return ""
	}
	runs := h.store.TakeFinished(in.SessionID)
	if len(runs) == 0 {
		return ""
	}
	lines := []string{"Background dispatches you started have ended; read each with `claude-code agents result <id>`:"}
	for _, r := range runs {
		line := fmt.Sprintf("- %s (%s, %s): %s", r.ID, r.Agent, r.Model, r.Status)
		if r.Error != "" {
			line += " — " + textx.Truncate(strings.Join(strings.Fields(r.Error), " "), 200)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// roomFYI is a room-wide note or done message: owner 2026-12-13 keeps those in the chatroom, out of the prompt.
func roomFYI(m subagents.Message) bool {
	room := m.To == "" || strings.HasPrefix(m.To, "#")
	return room && (m.Type == subagents.MessageNote || m.Type == subagents.MessageDone)
}

func formatPeerMessages(agent string, msgs []subagents.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Peer messages for @%s (reply via MCP `chatroom_send` or `claude-code chatroom @<sender> \"<text>\" --from %s`):", agent, agent)
	for _, m := range msgs {
		to := m.To
		if to == "" {
			to = "*"
		}
		text := strings.Join(strings.Fields(m.Text), " ")
		fmt.Fprintf(&b, "\n- #%d %s %s -> %s [%s]: %s", m.Seq, m.At.Local().Format("15:04:05"), m.From, to, m.Type, text)
	}
	return b.String()
}
