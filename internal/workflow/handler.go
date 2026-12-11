package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// HopPreparer equips a LaunchSpec with proxy/direct env and cleanup when driving subagents.Driver directly.
type HopPreparer func(ctx context.Context, spec subagents.LaunchSpec) (subagents.LaunchSpec, func(), error)

// UnifiedHandlerConfig wires roster lookup, route resolution, and execution for NewUnifiedAgentHandler.
type UnifiedHandlerConfig struct {
	Roster    subagents.Roster
	AgentsDir string
	Pool      *route.PoolTopology
	Resolve   RouteResolver
	Exec      Executor
	Drivers   []subagents.Driver
	Prepare   HopPreparer
	Base      subagents.LaunchSpec
}

// OpencodePiConfig aliases UnifiedHandlerConfig for callers constructing an OpenCode/Pi-focused handler.
type OpencodePiConfig = UnifiedHandlerConfig

// NewOpencodePiHandler returns an AgentHandlerFunc backed by the unified handler (OpenCode/Pi and any driver).
func NewOpencodePiHandler(cfg OpencodePiConfig) subagents.AgentHandlerFunc {
	return NewUnifiedAgentHandler(cfg)
}

// NewUnifiedAgentHandler builds one direct AgentHandlerFunc covering all 3 run modes, all runners (cli -p, agy, sdk,
// serve, pi), and all providers (Databricks, Anthropic, Google/Antigravity, OpenAI, GitHub, Magnitude).
func NewUnifiedAgentHandler(cfg UnifiedHandlerConfig) subagents.AgentHandlerFunc {
	return func(ctx context.Context, event subagents.AgentEvent, state subagents.AgentState) (subagents.AgentResult, error) {
		started := time.Now()
		roster := handlerRoster(cfg)
		spec, err := buildHandlerSpec(ctx, cfg, roster, event, state)
		if err != nil {
			return subagents.AgentResult{State: state, Duration: time.Since(started)}, err
		}
		if acquire := LimiterFromContext(ctx); acquire != nil {
			release, err := acquire(ctx)
			if err != nil {
				return subagents.AgentResult{State: state, Duration: time.Since(started)}, err
			}
			defer release()
		}
		comp, err := execHandlerSpec(ctx, cfg, spec, event.OnStream)
		return buildHandlerResult(spec, comp, state, time.Since(started)), err
	}
}

func handlerRoster(cfg UnifiedHandlerConfig) subagents.Roster {
	if len(cfg.Roster) > 0 {
		return cfg.Roster
	}
	return LoadRosterDir(cfg.AgentsDir)
}

func buildHandlerSpec(
	ctx context.Context, cfg UnifiedHandlerConfig, roster subagents.Roster,
	event subagents.AgentEvent, state subagents.AgentState,
) (subagents.LaunchSpec, error) {
	prompt, err := resolveEventPrompt(event)
	if err != nil {
		return subagents.LaunchSpec{}, err
	}
	spec := cfg.Base
	spec.Prompt = prompt
	spec.Workdir = cmp.Or(strings.TrimSpace(event.Workdir), spec.Workdir)
	spec.SessionID = cmp.Or(strings.TrimSpace(event.SessionID), spec.SessionID)
	spec.Role = cmp.Or(event.Role, spec.Role)
	spec.OutputSchema = pickSchemaBytes(event.OutputSchema, spec.OutputSchema)
	if event.Tools != nil {
		spec.Tools = *event.Tools
	}
	if state.SystemPrompt != "" {
		spec.SystemPrompt = state.SystemPrompt
	}
	resolved, err := resolveHandlerRoute(ctx, cfg, event)
	if err != nil {
		return subagents.LaunchSpec{}, err
	}
	spec.Route = resolved
	mode := cmp.Or(event.Mode, subagents.RunModeDirectLeaf)
	wantContract := event.Role != "" || event.Brief != nil || len(spec.OutputSchema) > 0
	if entry, ok := lookupRosterEntry(roster, spec.AgentType, state.Trace.TaskKey, string(event.Route.Agent), string(resolved.Agent)); ok {
		entry.ApplyToLaunchSpec(&spec, mode, roster, wantContract)
	}
	spec.AgentType = cmp.Or(spec.AgentType, string(resolved.Agent))
	spec.Trace = mergeHandlerTrace(spec.Trace, state.Trace, event.ID, state.Depth, resolved.Agent)
	return spec, nil
}

func pickSchemaBytes(primary, fallback []byte) []byte {
	if len(primary) > 0 {
		return slices.Clone(primary)
	}
	return slices.Clone(fallback)
}

func resolveEventPrompt(event subagents.AgentEvent) (string, error) {
	if p := strings.TrimSpace(event.Prompt); p != "" {
		return event.Prompt, nil
	}
	if event.Brief != nil {
		return event.Brief.Render()
	}
	return "", errors.New("workflow handler: event requires Prompt or Brief")
}

func resolveHandlerRoute(ctx context.Context, cfg UnifiedHandlerConfig, event subagents.AgentEvent) (route.Resolved, error) {
	if event.Resolved.Valid() {
		return event.Resolved, nil
	}
	ov := event.Route
	if ov.Runner == "" {
		if ov.Agent == route.AgentOpencode {
			ov.Runner = route.RunnerServe
		} else {
			ov.Runner = route.RunnerPi
		}
	}
	if cfg.Resolve != nil {
		resolved, err := cfg.Resolve(ctx, ov)
		if err == nil && !resolved.Valid() {
			return route.Resolved{}, errors.New("workflow handler: route resolver returned an incomplete route")
		}
		return resolved, err
	}
	if cfg.Base.Route.Valid() {
		return cfg.Base.Route, nil
	}
	return route.Resolved{}, errors.New("workflow handler: route resolution requires Resolved route or Resolve callback")
}

func mergeHandlerTrace(base, state subagents.Trace, id ids.DispatchID, depth int, agent route.AgentID) subagents.Trace {
	out := base
	if state.Run != "" && out.Run == "" {
		out.Run = state.Run
	}
	if state.Parent != "" && out.Parent == "" {
		out.Parent = state.Parent
	}
	if state.TaskKey != "" && out.TaskKey == "" {
		out.TaskKey = state.TaskKey
	}
	if id != "" {
		out.Dispatch = id
	} else if out.Dispatch == "" {
		out.Dispatch = dispatchID(agent)
	}
	if depth > out.Depth {
		out.Depth = depth
	}
	return out
}

func execHandlerSpec(
	ctx context.Context, cfg UnifiedHandlerConfig, spec subagents.LaunchSpec, onStream func(subagents.StreamMsg),
) (subagents.Completion, error) {
	emit := EventEmitterFromContext(ctx)
	forward := func(msg subagents.StreamMsg) {
		if ctx.Err() != nil {
			return
		}
		if onStream != nil {
			onStream(msg)
		}
		if emit != nil {
			emit(streamMsgToEvent(spec.AgentType, cmp.Or(spec.Trace.TaskKey, spec.AgentType), string(spec.Route.Runner), spec.Route.DisplayModel(), ctx, msg))
		}
	}
	if cfg.Exec != nil {
		if onStream != nil || emit != nil {
			if sse, ok := cfg.Exec.(subagents.StreamStepExecutor); ok {
				return sse.RunStepStream(ctx, spec, forward)
			}
		}
		return cfg.Exec.RunStep(ctx, spec)
	}
	return runWithDrivers(ctx, cfg, spec, forward)
}

func runWithDrivers(
	ctx context.Context, cfg UnifiedHandlerConfig, spec subagents.LaunchSpec, forward func(subagents.StreamMsg),
) (subagents.Completion, error) {
	drv := findDriver(cfg.Drivers, spec.Route.Agent, spec.Route.Runner)
	if drv == nil {
		return subagents.Completion{}, fmt.Errorf("workflow handler: no executor or driver for %s (%s)", spec.Route.Agent, spec.Route.Runner)
	}
	if cfg.Prepare != nil {
		prepared, cleanup, err := cfg.Prepare(ctx, spec)
		if err != nil {
			return subagents.Completion{}, err
		}
		if cleanup != nil {
			defer cleanup()
		}
		spec = prepared
	}
	handle, err := drv.Start(ctx, spec)
	if err != nil {
		return subagents.Completion{}, err
	}
	defer func() { _ = handle.Close() }()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for msg := range handle.Events() {
			forward(msg)
		}
	}()
	comp, waitErr := handle.Wait(ctx)
	<-drained
	return comp, waitErr
}

func findDriver(list []subagents.Driver, agent route.AgentID, runner route.Runner) subagents.Driver {
	for _, d := range list {
		if d != nil && d.Agent() == agent && slices.Contains(d.Runners(), runner) {
			return d
		}
	}
	return nil
}

func buildHandlerResult(
	spec subagents.LaunchSpec, comp subagents.Completion, state subagents.AgentState, dur time.Duration,
) subagents.AgentResult {
	hb := comp.Handback
	if hb == nil && comp.Answer != "" {
		hb = decodeResultHandback(comp.Answer)
	}
	nextVars := make(map[string]any, len(state.Vars)+2)
	for k, v := range state.Vars {
		nextVars[k] = v
	}
	if comp.Answer != "" {
		nextVars["answer"] = comp.Answer
	}
	if hb != nil {
		nextVars["handback"] = hb
	}
	state.Vars = nextVars
	return subagents.AgentResult{
		AgentType:  cmp.Or(spec.AgentType, string(spec.Route.Agent)),
		Answer:     comp.Answer,
		Handback:   hb,
		Completion: comp,
		State:      state,
		Duration:   dur,
	}
}

func decodeResultHandback(answer string) *subagents.Handback {
	m, err := DecodeHandback(answer)
	if err != nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var hb subagents.Handback
	if json.Unmarshal(raw, &hb) != nil || (hb.Status == "" && hb.Summary == "") {
		return nil
	}
	return &hb
}

func streamMsgToEvent(
	wfName, stage, runner, model string, ctx context.Context, msg subagents.StreamMsg,
) StreamEvent {
	path, depth := NestingFromContext(ctx)
	ev := StreamEvent{
		Workflow: wfName, Stage: stage, AgentType: wfName, Runner: runner, Model: model,
		Path: path, Depth: depth, At: msg.Timestamp,
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	switch msg.Kind {
	case subagents.StreamText:
		ev.Kind, ev.Delta = EventStageDelta, msg.Text
	case subagents.StreamThinking:
		ev.Kind, ev.Delta = EventStageThinking, msg.Text
	case subagents.StreamToolUse:
		ev.Kind, ev.ToolName, ev.Delta = EventToolCall, msg.ToolName, msg.Text
	case subagents.StreamToolResult:
		ev.Kind, ev.ToolName = EventToolResult, msg.ToolName
	case subagents.StreamUsage:
		ev.Kind, ev.Usage = EventStageUsage, msg.Usage
	case subagents.StreamError:
		ev.Kind, ev.Error = EventStageError, msg.Text
	default:
		ev.Kind, ev.Delta = EventStageStatus, msg.Text
	}
	return ev
}
