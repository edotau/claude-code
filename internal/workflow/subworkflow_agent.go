package workflow

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// SubWorkflowAgentOption configures a SubWorkflowAgent wrapper.
type SubWorkflowAgentOption func(*SubWorkflowAgent)

// WithSubAgentRoster attaches a loaded agents/<name>.md entry to a SubWorkflowAgent.
func WithSubAgentRoster(entry subagents.RosterEntry) SubWorkflowAgentOption {
	return func(a *SubWorkflowAgent) { a.entry = entry }
}

// WithSubAgentConfig attaches a RoleConfig to a SubWorkflowAgent.
func WithSubAgentConfig(cfg RoleConfig) SubWorkflowAgentOption {
	return func(a *SubWorkflowAgent) { a.cfg = cfg }
}

// WithSubAgentMemory binds a shared memo.Store into ctx on every SubWorkflowAgent run.
func WithSubAgentMemory(store memo.Store) SubWorkflowAgentOption {
	return func(a *SubWorkflowAgent) { a.memory = store }
}

// WithSubAgentMaxDepth caps nested workflow recursion (default DefaultMaxDepth).
func WithSubAgentMaxDepth(depth int) SubWorkflowAgentOption {
	return func(a *SubWorkflowAgent) {
		if depth > 0 {
			a.maxDepth = depth
		}
	}
}

// WithSubAgentParentPath sets the fallback parent nesting path (e.g. "main/analyze/parallel") when ctx carries none.
func WithSubAgentParentPath(path string) SubWorkflowAgentOption {
	return func(a *SubWorkflowAgent) { a.parentPath = strings.TrimSpace(path) }
}

// SubWorkflowAgent wraps any Workflow[subagents.AgentState] as a depth-guarded, stats-tracking ConfigAwareAgent.
type SubWorkflowAgent struct {
	workflow    Workflow[subagents.AgentState]
	name        string
	description string
	cfg         RoleConfig
	entry       subagents.RosterEntry
	memory      memo.Store

	maxDepth   int
	parentPath string

	mu            sync.RWMutex
	lastDepth     int
	lastPath      string
	execCount     int64
	totalDuration time.Duration
}

var (
	_ subagents.ConfigAwareAgent     = (*SubWorkflowAgent)(nil)
	_ Workflow[subagents.AgentState] = (*SubWorkflowAgent)(nil)
)

// NewSubWorkflowAgent wraps wf as a composable ConfigAwareAgent with nesting depth guards and thread-safe metrics.
func NewSubWorkflowAgent(
	name, desc string, wf Workflow[subagents.AgentState], opts ...SubWorkflowAgentOption,
) *SubWorkflowAgent {
	wfName := ""
	if wf != nil {
		wfName = wf.Name()
	}
	a := &SubWorkflowAgent{
		workflow:    wf,
		name:        cmp.Or(strings.TrimSpace(name), wfName, "subworkflow"),
		description: strings.TrimSpace(desc),
		maxDepth:    DefaultMaxDepth,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	if a.description == "" {
		a.description = a.entry.GetDescription()
	}
	return a
}

func (a *SubWorkflowAgent) Name() string                  { return a.name }
func (a *SubWorkflowAgent) GetDescription() string        { return a.description }
func (a *SubWorkflowAgent) GetSystemPrompt() string       { return a.entry.LeafSystemPrompt() }
func (a *SubWorkflowAgent) GetCapabilities() []string     { return a.entry.GetCapabilities() }
func (a *SubWorkflowAgent) Roster() subagents.RosterEntry { return a.entry }

// Stats returns thread-safe execution counts, duration averages, and latest nesting coordinates.
func (a *SubWorkflowAgent) Stats() SubWorkflowStats {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var avg time.Duration
	if a.execCount > 0 {
		avg = a.totalDuration / time.Duration(a.execCount)
	}
	path := a.lastPath
	if path == "" {
		path = a.name
		if a.parentPath != "" {
			path = a.parentPath + "/" + a.name
		}
	}
	return SubWorkflowStats{
		Name: a.name, Path: path, Depth: a.lastDepth, MaxDepth: a.maxDepth,
		ExecutionCount: a.execCount, TotalDuration: a.totalDuration, AvgDuration: avg,
	}
}

// Run executes the wrapped workflow with nesting checks, optional memory, and live stream event bridging.
func (a *SubWorkflowAgent) Run(
	ctx context.Context, event subagents.AgentEvent, state subagents.AgentState,
) (subagents.AgentResult, error) {
	if a.workflow == nil {
		return subagents.AgentResult{AgentType: a.name, State: state}, fmt.Errorf("subworkflow agent %q: nil workflow", a.name)
	}
	nextPath, nextDepth := a.nextNesting(ctx, state)
	limit := a.maxDepth
	if state.MaxDepth > 0 && state.MaxDepth < limit {
		limit = state.MaxDepth
	}
	if nextDepth > limit {
		return subagents.AgentResult{AgentType: a.name, State: state}, &SubWorkflowError{
			Path: nextPath, Stage: a.name, Depth: nextDepth, Err: fmt.Errorf("max workflow depth %d exceeded", limit),
		}
	}
	state = a.prepareState(event, state, nextPath, nextDepth, limit)
	runCtx := a.prepareCtx(ctx, nextPath, nextDepth, event.OnStream)
	started := time.Now()
	next, err := a.workflow.Dispatch(runCtx, state)
	dur := time.Since(started)
	a.recordStats(strings.Join(nextPath, "/"), nextDepth, dur)
	answer, _ := next.Vars["answer"].(string)
	hb, _ := next.Vars["handback"].(*subagents.Handback)
	return subagents.AgentResult{AgentType: a.name, Answer: answer, Handback: hb, State: next, Duration: dur}, err
}

// Dispatch satisfies Workflow[subagents.AgentState], delegating directly to Run.
func (a *SubWorkflowAgent) Dispatch(ctx context.Context, state subagents.AgentState) (subagents.AgentState, error) {
	res, err := a.Run(ctx, subagents.AgentEvent{Mode: subagents.RunModeDirectLeaf, Prompt: statePrompt(state)}, state)
	return res.State, err
}

// RunStream executes the subworkflow asynchronously over the standard non-blocking workflow Stream.
func (a *SubWorkflowAgent) RunStream(
	ctx context.Context, event subagents.AgentEvent, state subagents.AgentState, opts ...StreamOption,
) (*Stream, error) {
	if a.workflow == nil {
		return nil, fmt.Errorf("subworkflow agent %q: nil workflow", a.name)
	}
	return runAgentStream(ctx, a.name, func(runCtx context.Context, emit func(StreamEvent)) (subagents.AgentResult, error) {
		return a.Run(WithEventEmitter(runCtx, emit), event, state)
	}, opts...), nil
}

func (a *SubWorkflowAgent) prepareState(
	event subagents.AgentEvent, state subagents.AgentState, path []string, depth, limit int,
) subagents.AgentState {
	state.ParentPath = strings.Join(path, "/")
	state.Depth = depth
	state.MaxDepth = limit
	if state.SystemPrompt == "" {
		state.SystemPrompt = a.GetSystemPrompt()
	}
	if event.Prompt != "" {
		nextVars := make(map[string]any, len(state.Vars)+1)
		for k, v := range state.Vars {
			nextVars[k] = v
		}
		nextVars["prompt"] = event.Prompt
		state.Vars = nextVars
	}
	return state
}

func (a *SubWorkflowAgent) prepareCtx(
	ctx context.Context, path []string, depth int, onStream func(subagents.StreamMsg),
) context.Context {
	runCtx := WithNesting(ctx, path, depth)
	if a.memory != nil && MemoryFromContext(runCtx) == nil {
		runCtx = WithMemory(runCtx, a.memory)
	}
	if onStream != nil {
		prev := EventEmitterFromContext(runCtx)
		runCtx = WithEventEmitter(runCtx, func(ev StreamEvent) {
			if prev != nil {
				prev(ev)
			}
			if runCtx.Err() == nil {
				onStream(eventToStreamMsg(ev))
			}
		})
	}
	return runCtx
}

func (a *SubWorkflowAgent) nextNesting(ctx context.Context, state subagents.AgentState) ([]string, int) {
	parentPath, parentDepth := NestingFromContext(ctx)
	if len(parentPath) == 0 {
		raw := cmp.Or(strings.TrimSpace(state.ParentPath), a.parentPath)
		if raw != "" {
			parentPath = strings.Split(raw, "/")
		}
	}
	if parentDepth == 0 && state.Depth > 0 {
		parentDepth = state.Depth
	}
	return append(slices.Clone(parentPath), a.name), parentDepth + 1
}

func (a *SubWorkflowAgent) recordStats(path string, depth int, dur time.Duration) {
	a.mu.Lock()
	a.execCount++
	a.totalDuration += dur
	a.lastPath = path
	a.lastDepth = depth
	a.mu.Unlock()
}

func eventToStreamMsg(ev StreamEvent) subagents.StreamMsg {
	switch ev.Kind {
	case EventStageDelta:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamText, Text: ev.Delta}
	case EventStageThinking:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamThinking, Text: ev.Delta}
	case EventToolCall:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamToolUse, ToolName: ev.ToolName, Text: ev.Delta}
	case EventToolResult:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamToolResult, ToolName: ev.ToolName}
	case EventStageError:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamError, Text: ev.Error}
	default:
		return subagents.StreamMsg{Timestamp: ev.At, Kind: subagents.StreamStatus, Text: cmp.Or(ev.Delta, string(ev.Kind))}
	}
}
