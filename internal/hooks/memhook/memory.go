package memhook

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/preflight"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// Start injects the memory bank (auto-scaffolding it for safe roots) as additionalContext.
func Start(in *core.Input) core.Result {
	if in != nil && in.SubagentID() != "" {
		return core.Result{}
	}
	hctx, cancel := core.HookContext("memory-start")
	defer cancel()
	cwd := cwdOf(in)
	now := time.Now()
	var ctx, notice, plansLine string
	var mu sync.Mutex // the three legs mark concurrently
	legs := map[string]time.Duration{}
	mark := func(leg string, start time.Time) {
		mu.Lock()
		defer mu.Unlock()
		legs[leg] += time.Since(start)
	}
	t0 := time.Now()
	claude.NoteSession(in.SessionID) // a session the launcher never named (/clear, a fork) still resumes on its launch
	mark("note", t0)
	parallel.Rethrow(parallel.All(3, func(i int) error {
		t := time.Now()
		switch i {
		case 0:
			ctx = memory.StartSession(in.SessionID, cwd, now, mark)
			mark("session", t)
		case 1:
			reg := loadRegistry() // one registry load serves the served refresh and the pin check
			pins := pinsOf(hctx, reg, now)
			mark("pins", t)
			t = time.Now()
			refreshServed(reg, pins, cwd, now)
			mark("served", t)
			t = time.Now()
			notice = preflightNotice(reg, pins)
			mark("notice", t)
		default:
			plansLine = openPlansLine(cwd)
			mark("plans", t)
		}
		return nil
	})...)
	res := core.Result{Context: core.JoinContext(ctx, notice, plansLine), Legs: legs}
	if t := time.Now(); !memory.IsUpdateChild() {
		res.SystemMessage = memory.ConsumeCatchupNote()
		mark("catchup", t)
	}
	res = withResume(in, res, cwd, now, mark)
	return res
}

// withResume adds the compact/clear resume note and, after a compact, the steward handoff body that fits.
func withResume(in *core.Input, res core.Result, cwd string, now time.Time, mark func(string, time.Time)) core.Result {
	if in.Source != "compact" && in.Source != "clear" {
		return res
	}
	if in.SessionID != "" {
		_ = os.Remove(core.SeenFile("guidance/seen", in.SessionID))
	}
	defer mark("resume", time.Now())
	note := memory.ResumeNote(in.Source, in.SessionID, cwd, now)
	if note == "" {
		return res
	}
	res.SystemMessage = core.JoinNonEmpty("; ", res.SystemMessage, note)
	body := ""
	if in.Source == "compact" {
		remaining := core.ContextCapChars - len(core.JoinContext(res.Context, note)) - len("\n\n")
		body = memory.TypedHandoffBody(in.SessionID, cwd, remaining)
		if body == "" {
			body = memory.StewardHandoffBodyBudget(in.SessionID, now, remaining)
		}
	}
	res.Context = core.JoinContext(res.Context, body, note)
	return res
}

// StartText is Start's context for an audit (doctor prompts): nothing is written, spawned or consumed.
func StartText(in *core.Input) core.Result {
	ctx, cancel := core.HookContext("memory-start")
	defer cancel()
	now := time.Now()
	reg := loadRegistry()
	return core.Result{Context: core.JoinContext(memory.SessionText(in.SessionID, cwdOf(in), now), preflightNotice(reg, pinsOf(ctx, reg, now)))}
}

// cwdOf is the hook payload's cwd, else the process's.
func cwdOf(in *core.Input) string {
	if in.CWD != "" {
		return in.CWD
	}
	cwd, _ := os.Getwd()
	return cwd
}

// preflightNotice is the static pin check (cached listings only): one short line when something needs a fix.
func preflightNotice(reg *providers.Registry, pins []preflight.Pin) string {
	if reg == nil {
		return ""
	}
	return preflight.StaticLine(reg, pins)
}

// pinsOf runs the pin check once per start; nil without a registry.
func pinsOf(ctx context.Context, reg *providers.Registry, now time.Time) []preflight.Pin {
	if reg == nil {
		return nil
	}
	return preflight.Check(ctx, reg, now)
}

// loadRegistry is the provider registry, nil when it cannot load.
func loadRegistry() *providers.Registry {
	reg, err := loadProviders()
	if err != nil {
		return nil
	}
	return reg
}

// loadProviders reads the provider registry (vault included); tests count it.
var loadProviders = providers.Load

func Recall(in *core.Input) core.Result {
	if core.AutomatedDelivery(in.Prompt) {
		return core.Result{}
	}
	ctx, cancel := core.HookContext("memory-recall")
	defer cancel()
	return core.Result{Context: memory.PromptRecall(ctx, in.SessionID, in.Prompt)}
}

// AgentInput returns in with TranscriptPath set to a synthesized Claude-shaped transcript; others pass unchanged.
func AgentInput(in *core.Input) *core.Input {
	kind := agentKind(in)
	if kind == "" {
		return in
	}
	path, ok := memory.SynthAgentTranscript(kind, in.SessionID, in.CWD, in.TranscriptPath)
	if !ok {
		return in
	}
	out := *in
	out.TranscriptPath = path
	return &out
}

// agentKind names the memory source whose transcript AgentInput synthesizes, or "" for a Claude-shaped input.
func agentKind(in *core.Input) string {
	switch {
	case in.Agent() == core.AgentOpencode:
		return memory.SourceOpencode
	case in.Agent() == core.AgentCopilot && in.TranscriptPath != "":
		return memory.SourceCopilot
	case in.Agent() == core.AgentCodex && in.TranscriptPath != "":
		return memory.SourceCodex
	}
	return ""
}

// updateNotSaved is the visible line when the Stop hook proceeds without an update.
const updateNotSaved = "memory update NOT saved; run `claude-code memory update`"

// sessionUpdate spawns a detached update; a failed spawn proceeds with a note and SessionEnd/PreCompact retry.
func sessionUpdate(in *core.Input) (notSaved bool) {
	dispatched := false
	defer func() {
		if !dispatched {
			memory.RefreshEmbeddingsDetached(in.CWD)
		}
	}()
	if !memory.Updatable(in.SessionID, in.TranscriptPath) {
		return false
	}
	r := updateRequest(in)
	onDispatch := r.OnDispatch
	r.OnDispatch = func(trigger string, work int, now time.Time) {
		dispatched = true
		onDispatch(trigger, work, now)
	}
	g := memory.UpdateIfNew(r, memory.TriggerStop, time.Now())
	return g.FailedOpen || g.Blocked
}

// End (SessionEnd) updates the final state when total work crosses the floor and exceeds the last dispatch's count.
func End(in *core.Input) core.Result {
	in = AgentInput(sessionRootInput(in))
	memory.RefreshStaleEmbeddings(in.CWD)
	memory.PruneSessionState(time.Now()) // here, not at SessionStart: nobody waits on a closing session
	if !memory.Updatable(in.SessionID, in.TranscriptPath) {
		return core.Result{}
	}
	memory.UpdateIfNew(updateRequest(in), memory.TriggerSessionEnd, time.Now())
	return core.Result{}
}

// updateRequest is in's update ask; each dispatch logs to the session's linked-worktree ledger.
func updateRequest(in *core.Input) memory.UpdateRequest {
	return memory.UpdateRequest{SessionID: in.SessionID, Transcript: in.TranscriptPath, CWD: in.CWD,
		OnDispatch: func(trigger string, work int, now time.Time) {
			logUpdateToLedger(in.CWD, in.SessionID, trigger, work, now)
		}}
}

// logUpdateToLedger notes an update in the session's linked-worktree ledger; best effort, never fatal.
func logUpdateToLedger(cwd, sessionID, trigger string, work int, now time.Time) {
	_, _ = worktree.AppendLedger(cwd, fmt.Sprintf("update (%s): %d edits, session %s", trigger, work, sessionID), now)
}

// sessionRoot reads the session's recorded root; tests count it.
var sessionRoot = memory.SessionRoot

func sessionRootInput(in *core.Input) *core.Input {
	copy := *in
	copy.CWD = sessionRoot(in.SessionID, in.CWD)
	return &copy
}

// openPlansLine is one line naming cwd's repo's open recent plans and their next task, "" when none.
func openPlansLine(cwd string) string {
	top, _ := paths.CheckoutOf(cwd)
	if top == "" {
		return ""
	}
	var parts []string
	for _, p := range plans.OpenPlans(top, 5) {
		parts = append(parts, fmt.Sprintf("%s %d/%d → %s", p.Slug, p.Ticked, p.Total, p.Next))
	}
	if len(parts) == 0 {
		return ""
	}
	return "plans open: " + strings.Join(parts, "; ")
}
