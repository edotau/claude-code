package event

import "context"

// HookAction describes an advisory hook effect; there are no deny, block or ask actions.
type HookAction string

// Non-blocking hook actions.
const (
	ActionAllow   HookAction = "allow"
	ActionRewrite HookAction = "rewrite"
	ActionContext HookAction = "context"
	ActionNotify  HookAction = "notify"
)

// IsValid reports one of the four non-blocking actions.
func (a HookAction) IsValid() bool {
	return a == ActionAllow || a == ActionRewrite || a == ActionContext || a == ActionNotify
}

// HookDecision is one module's output; agent-specific rendering belongs to the hook runtime.
type HookDecision struct {
	Action            HookAction     `json:"action"`
	AdditionalContext string         `json:"additional_context,omitempty"`
	UpdatedInput      map[string]any `json:"updated_input,omitempty"` // partial tool-input rewrite
	SystemMessage     string         `json:"system_message,omitempty"`
	MaskedOutput      any            `json:"masked_output,omitempty"` // replacement model-visible tool output
	Module            string         `json:"module,omitempty"`
	ElapsedMS         float64        `json:"elapsed_ms"`
	// Items names what AdditionalContext offers (section ids, note names), never its text; telemetry counts repeats by it.
	Items []string `json:"items,omitempty"`
}

// HookHandler declares one module; callers isolate failures and continue without a safety gate.
type HookHandler interface {
	Name() string
	Events() []HookEvent
	Handle(ctx context.Context, in HookInput) (HookDecision, error)
}
