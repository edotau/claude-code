package msg

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/route"
)

// ToolDef is a client-executed function and its JSON Schema input contract.
type ToolDef struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Strict      bool
}

// ToolChoice uses auto, any, none, or tool; only tool carries a Name.
type ToolChoice struct {
	Mode string
	Name string
}

// ThinkingConfig carries both token-budget and effort-based reasoning controls.
type ThinkingConfig struct {
	Enabled      bool
	BudgetTokens int
	Effort       route.Effort
}
