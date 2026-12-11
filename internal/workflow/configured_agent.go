package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// ConfiguredAgent pairs a loaded agents/<name>.md RosterEntry + RoleConfig with a runnable AgentHandler.
type ConfiguredAgent struct {
	name    string
	entry   subagents.RosterEntry
	cfg     RoleConfig
	roster  subagents.Roster
	handler subagents.AgentHandler

	mu            sync.RWMutex
	execCount     int64
	totalDuration time.Duration
}

var (
	_ subagents.ConfigAwareAgent     = (*ConfiguredAgent)(nil)
	_ Workflow[subagents.AgentState] = (*ConfiguredAgent)(nil)
)

// NewConfiguredAgent wraps entry, cfg, and handler as a runnable, config-aware agent.
func NewConfiguredAgent(
	entry subagents.RosterEntry, cfg RoleConfig, roster subagents.Roster, handler subagents.AgentHandler,
) *ConfiguredAgent {
	name := cmp.Or(strings.TrimSpace(entry.Name), strings.TrimSpace(cfg.AgentType), string(cfg.Route.Agent), "agent")
	return &ConfiguredAgent{name: name, entry: entry, cfg: cfg, roster: roster, handler: handler}
}

func (ca *ConfiguredAgent) Name() string                  { return ca.name }
func (ca *ConfiguredAgent) GetDescription() string        { return ca.entry.GetDescription() }
func (ca *ConfiguredAgent) GetSystemPrompt() string       { return ca.entry.LeafSystemPrompt() }
func (ca *ConfiguredAgent) GetCapabilities() []string     { return ca.entry.GetCapabilities() }
func (ca *ConfiguredAgent) Roster() subagents.RosterEntry { return ca.entry }
func (ca *ConfiguredAgent) RoleConfig() RoleConfig        { return ca.cfg }

// SystemPromptFor returns the prompt for mode (RunModeInSession, RunModeDispatch, or RunModeDirectLeaf).
func (ca *ConfiguredAgent) SystemPromptFor(mode subagents.AgentRunMode, wantContract bool) string {
	return ca.entry.SystemPromptFor(mode, ca.roster, wantContract)
}

// Stats returns thread-safe execution counts and duration totals for ca.
func (ca *ConfiguredAgent) Stats() SubWorkflowStats {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	var avg time.Duration
	if ca.execCount > 0 {
		avg = ca.totalDuration / time.Duration(ca.execCount)
	}
	return SubWorkflowStats{
		Name: ca.name, Path: ca.name, ExecutionCount: ca.execCount,
		TotalDuration: ca.totalDuration, AvgDuration: avg,
	}
}

// Run applies ca's roster configuration and mode-aware system prompt, then delegates to ca.handler.
func (ca *ConfiguredAgent) Run(
	ctx context.Context, event subagents.AgentEvent, state subagents.AgentState,
) (subagents.AgentResult, error) {
	if ca.handler == nil {
		return subagents.AgentResult{AgentType: ca.name, State: state}, fmt.Errorf("agent %q: nil handler", ca.name)
	}
	mode := cmp.Or(event.Mode, subagents.RunModeDirectLeaf)
	event.Mode = mode
	event.Route = MergeOverlay(ca.cfg.Route, event.Route)
	wantContract := event.Role != "" || event.Brief != nil || len(event.OutputSchema) > 0
	if state.SystemPrompt == "" {
		state.SystemPrompt = ca.entry.SystemPromptFor(mode, ca.roster, wantContract)
	}
	if state.Trace.TaskKey == "" {
		state.Trace.TaskKey = ca.name
	}
	started := time.Now()
	res, err := ca.handler.Run(ctx, event, state)
	elapsed := time.Since(started)
	ca.mu.Lock()
	ca.execCount++
	ca.totalDuration += elapsed
	ca.mu.Unlock()
	if res.AgentType == "" {
		res.AgentType = ca.name
	}
	if res.Duration == 0 {
		res.Duration = elapsed
	}
	return res, err
}

// Dispatch satisfies Workflow[AgentState] using prompt/input from state.Vars.
func (ca *ConfiguredAgent) Dispatch(ctx context.Context, state subagents.AgentState) (subagents.AgentState, error) {
	prompt := statePrompt(state)
	if prompt == "" {
		return state, fmt.Errorf("agent %q: state.Vars requires a non-empty prompt or input", ca.name)
	}
	res, err := ca.Run(ctx, subagents.AgentEvent{Mode: subagents.RunModeDirectLeaf, Prompt: prompt}, state)
	if err != nil {
		return res.State, err
	}
	if res.Completion.Status != "" && res.Completion.Status != status.DispatchOK {
		return res.State, fmt.Errorf("agent %s failed (%s): %s", ca.name, res.Completion.Status, res.Completion.Error)
	}
	return res.State, nil
}

// RunStream executes ca asynchronously and delivers live StreamEvents over the standard non-blocking workflow Stream.
func (ca *ConfiguredAgent) RunStream(
	ctx context.Context, event subagents.AgentEvent, state subagents.AgentState, opts ...StreamOption,
) (*Stream, error) {
	if ca.handler == nil {
		return nil, fmt.Errorf("agent %q: nil handler", ca.name)
	}
	return runAgentStream(ctx, ca.name, func(runCtx context.Context, emit func(StreamEvent)) (subagents.AgentResult, error) {
		ev := event
		prev := ev.OnStream
		ev.OnStream = func(msg subagents.StreamMsg) {
			if prev != nil {
				prev(msg)
			}
			emit(streamMsgToEvent(ca.name, ca.name, "", "", runCtx, msg))
		}
		return ca.Run(WithEventEmitter(runCtx, emit), ev, state)
	}, opts...), nil
}

func statePrompt(state subagents.AgentState) string {
	for _, k := range []string{"prompt", "input", "answer"} {
		if s, ok := state.Vars[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func runAgentStream(
	ctx context.Context, name string,
	run func(context.Context, func(StreamEvent)) (subagents.AgentResult, error),
	opts ...StreamOption,
) *Stream {
	cfg := resolveStreamConfig(opts)
	runCtx, userCancel := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	stop, closeStop, finished := deliveryStop(runCtx)
	sink := newStreamSink(ch, stop, cfg)
	cancel := func() { closeStop(); userCancel() }
	s := &Stream{ch: ch, done: done, cancel: cancel, abandon: sink.abandon}
	go sink.runForwarder(ch)
	go func() {
		defer close(done)
		defer userCancel()
		started := time.Now()
		res, err := run(runCtx, sink.push)
		if runCtx.Err() != nil {
			closeStop()
		}
		finished.Store(true)
		rep := agentResultReport(name, res, err, time.Since(started))
		s.report, s.err = rep, err
		doneEv := StreamEvent{
			Kind: EventWorkflowDone, Workflow: name, Status: rep.Status,
			ElapsedMS: rep.DurationMS, At: time.Now().UTC(),
		}
		if err != nil {
			doneEv.Error = err.Error()
		}
		sink.finish(doneEv)
	}()
	return s
}

func agentResultReport(name string, res subagents.AgentResult, err error, elapsed time.Duration) RunReport {
	st := status.WorkPassed
	if err != nil {
		if errors.Is(err, context.Canceled) {
			st = status.WorkCanceled
		} else {
			st = status.WorkFailed
		}
	}
	outputs := map[string]any{}
	if res.Answer != "" {
		outputs["answer"] = res.Answer
	}
	if res.Handback != nil {
		outputs["handback"] = res.Handback
	}
	return RunReport{
		Name:       name,
		Status:     st,
		Outputs:    outputs,
		DurationMS: float64(elapsed) / float64(time.Millisecond),
	}
}

func withOverlay(cfg RoleConfig, ov route.Overlay) RoleConfig {
	return cfg.WithOverlay(ov)
}
