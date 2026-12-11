package subagents

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
)

// AgentRunMode names which of the three universal execution paths an agent runs in across any provider or host.
type AgentRunMode string

const (
	// RunModeInSession is host-native subagent usage inside a live session (Claude Code, Antigravity, Gemini, Codex,
	// Copilot, OpenCode); it preserves full authored agents/<name>.md bodies including relay wrapper instructions.
	RunModeInSession AgentRunMode = "in_session"
	// RunModeDispatch is headless routed execution via claude-code agents dispatch/ask across any provider and runner.
	RunModeDispatch AgentRunMode = "dispatch"
	// RunModeDirectLeaf is direct programmatic execution through AgentHandlerFunc or SubWorkflowAgent as a terminal leaf.
	RunModeDirectLeaf AgentRunMode = "direct_leaf"
)

// IsValid reports a defined agent execution mode.
func (m AgentRunMode) IsValid() bool {
	return m == RunModeInSession || m == RunModeDispatch || m == RunModeDirectLeaf
}

// AgentEvent is one typed request entering an AgentHandler (prompt, brief, route overlay, and stream callback).
type AgentEvent struct {
	ID           ids.DispatchID
	Mode         AgentRunMode
	Prompt       string
	Brief        *Brief
	Workdir      string
	SessionID    string
	Route        route.Overlay
	Resolved     route.Resolved // pre-resolved route when already planned; zero asks the handler to resolve
	Role         BriefRole
	Tools        *bool // nil defaults to tools enabled; explicit false disables tools
	OutputSchema []byte
	OnStream     func(StreamMsg) // optional live delta callback; must be non-blocking
}

// AgentState carries typed working context across workflow steps and nested SubWorkflowAgents.
type AgentState struct {
	Trace        Trace
	ParentPath   string
	Depth        int
	MaxDepth     int
	SystemPrompt string
	Vars         map[string]any
	Files        []string
}

// AgentResult is the direct typed outcome of an AgentHandler or SubWorkflowAgent run.
type AgentResult struct {
	AgentType  string
	Answer     string
	Handback   *Handback
	Completion Completion
	State      AgentState
	Duration   time.Duration
}

// AgentHandler executes one typed agent turn (for example an OpenCode serve/CLI or Pi warm-pool/RPC handler).
type AgentHandler interface {
	Run(ctx context.Context, event AgentEvent, state AgentState) (AgentResult, error)
}

// AgentHandlerFunc adapts a plain Go function into an AgentHandler.
type AgentHandlerFunc func(ctx context.Context, event AgentEvent, state AgentState) (AgentResult, error)

// Run invokes f directly, implementing AgentHandler.
func (f AgentHandlerFunc) Run(ctx context.Context, event AgentEvent, state AgentState) (AgentResult, error) {
	return f(ctx, event, state)
}

// ConfigAwareAgent pairs a runnable AgentHandler with its loaded agents/<name>.md configuration.
type ConfigAwareAgent interface {
	AgentHandler
	Name() string
	GetDescription() string
	GetSystemPrompt() string
	GetCapabilities() []string
	Roster() RosterEntry
}
