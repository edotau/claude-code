package subagents

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// LaunchSpec is the fully resolved input to a driver; no ambient route lookup is needed.
type LaunchSpec struct {
	ExpectEdit      bool             `json:"expect_edit,omitempty"`
	Trace           Trace            `json:"trace"`
	Route           route.Resolved   `json:"route"`
	Workdir         string           `json:"workdir"`
	Prompt          string           `json:"prompt"`
	SystemPrompt    string           `json:"system_prompt,omitempty"`
	Env             []string         `json:"-"` // launch-only; credential values must never reach records
	Tools           bool             `json:"tools"`
	AllowedTools    []string         `json:"allowed_tools,omitempty"`
	DisallowedTools []string         `json:"disallowed_tools,omitempty"`
	MaxTurns        int              `json:"max_turns,omitempty"`
	ReadOnly        bool             `json:"read_only,omitempty"`
	Live            bool             `json:"live"`
	Budget          meter.BudgetSpec `json:"budget,omitzero"`
	Limits          []meter.Limit    `json:"limits,omitempty"` // report-only (R40): read after the run, never enforced
	Abilities       []AbilityPlan    `json:"abilities,omitempty"`
	AgentType       string           `json:"agent_type,omitempty"`
	Role            BriefRole        `json:"role,omitempty"`
	SessionID       string           `json:"session_id,omitempty"`
	Owner           string           `json:"owner,omitempty"` // the host session that started the dispatch
	OutputSchema    []byte           `json:"output_schema,omitempty"`
	Attach          []string         `json:"attach,omitempty"`
	Try             int              `json:"try,omitempty"` // 1-based try of the dispatch this launch is; 0 outside a dispatch
}

// SessionHandle owns one session; callers drain Events while waiting, then close the handle.
type SessionHandle interface {
	Events() <-chan StreamMsg
	Steer(ctx context.Context, msg string) error
	Cancel(ctx context.Context, phase status.CancelPhase) error
	Wait(ctx context.Context) (Completion, error) // returns partial output on failure; a wait timeout is not completion
	Close() error
}

// Stream kind spellings; Kind remains a string so consumers can preserve future agent extensions.
const (
	StreamText       = "text"
	StreamThinking   = "thinking"
	StreamToolUse    = "tool_use"
	StreamToolResult = "tool_result"
	StreamUsage      = "usage"
	StreamStatus     = "status"
	StreamError      = "error"
	StreamDone       = "done"
)

// StreamMsg is one normalized driver event; thinking is progress, not an idle interval.
type StreamMsg struct {
	Timestamp time.Time    `json:"timestamp"`
	Kind      string       `json:"kind"`
	Text      string       `json:"text,omitempty"`
	ToolName  string       `json:"tool_name,omitempty"`
	Usage     *meter.Usage `json:"usage,omitempty"`
	SessionID string       `json:"session_id,omitempty"`
	Raw       []byte       `json:"-"` // original agent bytes; kept in memory, not exposed on the public stream
}

// Driver executes a resolved route; selection, credential resolution and ability binding live above core.
type Driver interface {
	Agent() route.AgentID // runner implementations report the requested agent, never pi
	Runners() []route.Runner
	Abilities() []AbilityRow
	Start(ctx context.Context, spec LaunchSpec) (SessionHandle, error)
	Version(ctx context.Context) (string, error)
}

// StepExecutor executes one resolved LaunchSpec and returns its Completion; implementations honor cancellation.
type StepExecutor interface {
	RunStep(ctx context.Context, spec LaunchSpec) (Completion, error)
}

// StreamStepExecutor is optionally implemented by a step executor that streams normalized driver events.
// Implementations invoke onMsg sequentially while RunStepStream executes and never after it returns;
// callers must keep onMsg non-blocking so slow sinks cannot stall the underlying driver loop.
type StreamStepExecutor interface {
	RunStepStream(ctx context.Context, spec LaunchSpec, onMsg func(StreamMsg)) (Completion, error)
}
