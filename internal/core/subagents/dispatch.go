package subagents

import (
	"encoding/json"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
)

// TakeoverFailedSuffix names the marker a sweep writes beside a lost record whose takeover could not start, so the
// owner's main session is told to finish the run (owner, 2026-12-13, D3).
const TakeoverFailedSuffix = ".takeover-failed"

// OwnerIndexDir holds one <owner>.ids file per owning session beside the records, listing each record id it owns.
const OwnerIndexDir = "owners"

type ExecutionEvidence struct {
	ToolsRequested    bool      `json:"tools_requested"`
	ReadOnly          bool      `json:"read_only"`
	ToolsObserved     bool      `json:"tools_observed"`
	Schema            int       `json:"schema"`
	Workspace         string    `json:"workspace,omitempty"`
	Delta             []string  `json:"delta,omitempty"`
	Terminal          string    `json:"terminal,omitempty"`
	LastActivity      time.Time `json:"last_activity,omitzero"`
	LastProgress      time.Time `json:"last_progress,omitzero"`
	ActiveTools       int       `json:"active_tools,omitempty"`
	NoEdit            bool      `json:"no_edit,omitempty"`
	ReadOnlyViolation *bool     `json:"read_only_violation,omitempty"`
	SilentNoOp        bool      `json:"silent_no_op,omitempty"`
}

func (evidence *ExecutionEvidence) SetTerminal(observed bool) {
	evidence.Schema, evidence.Terminal = 1, "missing"
	if observed {
		evidence.Terminal = "confirmed"
	}
}

// Dispatch records one attempt, not the verdict of its owning step; Limit identifies a reached cap (C8).
type Dispatch struct {
	Evidence        ExecutionEvidence     `json:"evidence,omitzero"`
	Schema          int                   `json:"schema"`
	ID              ids.DispatchID        `json:"id"`
	Trace           Trace                 `json:"trace"`
	Time            time.Time             `json:"time"`
	Status          status.DispatchStatus `json:"status"`
	ErrorKind       status.ErrorKind      `json:"error_kind,omitempty"`
	Error           string                `json:"error,omitempty"`
	FailKind        status.FailKind       `json:"fail_kind,omitempty"`
	Route           route.Resolved        `json:"route"`
	Request         route.Overlay         `json:"request"`
	Plan            *route.RoutePlan      `json:"plan,omitempty"`
	Budget          meter.BudgetSpec      `json:"budget,omitzero"`
	Limit           *meter.LimitHit       `json:"limit,omitempty"`
	Usage           meter.Usage           `json:"usage"`                   // every try summed: what was charged
	Answered        meter.Usage           `json:"answered_usage,omitzero"` // the last try alone, when more than one ran
	Spend           meter.Spend           `json:"spend"`
	Context         *meter.Context        `json:"context,omitempty"`
	Abilities       []AbilityPlan         `json:"abilities,omitempty"`
	Answer          string                `json:"answer,omitempty"`           // masked terminal answer, clipped at MaxRecordAnswerBytes
	AnswerTruncated bool                  `json:"answer_truncated,omitempty"` // true when full answer lives only in .events.jsonl
	PartialOutput   string                `json:"partial_output,omitempty"`
	AgentType       string                `json:"agent_type,omitempty"`
	Role            BriefRole             `json:"role,omitempty"`
	Description     string                `json:"description,omitempty"` // the task's first line, scrubbed and clipped
	ReportedModel   string                `json:"reported_model,omitempty"`
	SessionID       string                `json:"session_id,omitempty"`
	CWD             string                `json:"cwd,omitempty"`
	Harness         string                `json:"harness,omitempty"` // the harness build revision, so a label can be tied to code
	Head            string                `json:"head,omitempty"`    // CWD's git HEAD when the dispatch started
	PID             int                   `json:"pid,omitempty"`
	PIDStart        string                `json:"pid_start,omitempty"`
	Owner           string                `json:"owner,omitempty"`
	Detached        bool                  `json:"detached,omitempty"` // true when owned by the proxy daemon
	Live            bool                  `json:"live,omitempty"`
	Launch          *LaunchReceipt        `json:"launch,omitempty"`
	Serve           *servers.Lease        `json:"serve,omitempty"`
	Changed         []string              `json:"changed,omitempty"`
	Base            string                `json:"base,omitempty"`  // the git revision the leaf started from
	Patch           string                `json:"patch,omitempty"` // unified diff against Base, computed by the harness
	FirstTokenMS    int64                 `json:"first_token_ms,omitempty"`
	DurationMS      int64                 `json:"duration_ms,omitempty"`
	Losses          []loss.Loss           `json:"losses,omitempty"`
}

// LaunchReceipt records names and paths only; actual environment values belong solely to LaunchSpec.
type LaunchReceipt struct {
	EnvNames     []string `json:"env_names,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	ConfigFiles  []string `json:"config_files,omitempty"`
}

// Completion is the terminal result delivered by one attempt, not a judgment of the owning step.
type Completion struct {
	Evidence        ExecutionEvidence     `json:"evidence,omitzero"`
	Trace           Trace                 `json:"trace"`
	Status          status.DispatchStatus `json:"status"`
	ErrorKind       status.ErrorKind      `json:"error_kind,omitempty"`
	Error           string                `json:"error,omitempty"`
	Route           route.Resolved        `json:"route"`
	Budget          meter.BudgetSpec      `json:"budget,omitzero"`
	Limit           *meter.LimitHit       `json:"limit,omitempty"`
	Usage           meter.Usage           `json:"usage"`
	Spend           meter.Spend           `json:"spend"`
	Context         *meter.Context        `json:"context,omitempty"`
	Abilities       []AbilityPlan         `json:"abilities,omitempty"`
	PartialOutput   string                `json:"partial_output,omitempty"`
	Answer          string                `json:"answer"`
	Structured      json.RawMessage       `json:"structured,omitempty"` // the validated typed output
	Base            string                `json:"base,omitempty"`
	Patch           string                `json:"patch,omitempty"` // unified diff against Base, computed by the harness
	Handback        *Handback             `json:"handback,omitempty"`
	Verify          *Check                `json:"verify,omitempty"`
	FindingsOpen    *int                  `json:"findings_open"` // nil is unjudged; a pointer to zero is judged clean
	Changed         []string              `json:"changed,omitempty"`
	ChildrenRunning []ids.DispatchID      `json:"children_running,omitempty"` // relay exit does not finish its children
	SessionID       string                `json:"session_id,omitempty"`
	FirstTokenMS    int64                 `json:"first_token_ms,omitempty"`
	At              time.Time             `json:"at"`
}

// Envelope is the versioned dispatch JSON result; partial output never implies success.
type Envelope struct {
	Evidence        ExecutionEvidence     `json:"evidence,omitzero"`
	Schema          int                   `json:"schema"`
	Trace           Trace                 `json:"trace"`
	Status          status.DispatchStatus `json:"status"`
	ErrorKind       status.ErrorKind      `json:"error_kind,omitempty"`
	Error           string                `json:"error,omitempty"`
	Route           route.Resolved        `json:"route"`
	Requested       *route.Overlay        `json:"requested,omitempty"`
	Budget          meter.BudgetSpec      `json:"budget,omitzero"`
	Limit           *meter.LimitHit       `json:"limit,omitempty"`
	Usage           meter.Usage           `json:"usage"`
	Spend           meter.Spend           `json:"spend"`
	Context         *meter.Context        `json:"context,omitempty"`
	Abilities       []AbilityPlan         `json:"abilities,omitempty"`
	PartialOutput   string                `json:"partial_output,omitempty"`
	Answer          string                `json:"answer"`
	Structured      json.RawMessage       `json:"structured,omitempty"`
	Handback        *Handback             `json:"handback,omitempty"`
	Verify          *Check                `json:"verify,omitempty"`
	FindingsOpen    *int                  `json:"findings_open"`
	Changed         []string              `json:"changed,omitempty"`
	ChildrenRunning []ids.DispatchID      `json:"children_running,omitempty"`
	SessionID       string                `json:"session_id,omitempty"`
	FirstTokenMS    int64                 `json:"first_token_ms,omitempty"`
	DurationMS      int64                 `json:"duration_ms,omitempty"`
	Turns           int                   `json:"turns,omitempty"`
	Losses          []loss.Loss           `json:"losses,omitempty"`
}
