package meter

import "time"

// Budget names which limit stopped or warned a run (C8: the one enum, shared by limits and completions).
type Budget string

// Budgets.
const (
	BudgetDeadline Budget = "deadline" // the attempt's wall-clock limit
	BudgetStall    Budget = "stall"    // silent before any output
	BudgetIdle     Budget = "idle"     // silent after output or a tool call
	BudgetOutput   Budget = "output"   // the model's output token limit
	BudgetContext  Budget = "context"  // the window overflowed again after the one re-pick
	BudgetTokens   Budget = "tokens"   // a token cap; the limit's scope says which
	BudgetCost     Budget = "cost"     // the agent's own money or credit cap
	BudgetTurns    Budget = "turns"    // the agent's own turn cap
	BudgetSpend    Budget = "spend"    // the harness's session or day spend cap
	BudgetChildren Budget = "children" // live children per parent
	BudgetDepth    Budget = "depth"    // nesting depth
	BudgetLeaves   Budget = "leaves"   // a contract's sub-contract count
	BudgetContract Budget = "contract" // legacy, read-only: new writes use tokens, leaves or deadline
)

// Valid reports one of the twelve current values or the legacy contract value (it still reads from old records).
func (b Budget) Valid() bool { return b.Writable() || b == BudgetContract }

// Writable reports one of the twelve values a new record may carry; legacy contract is excluded.
func (b Budget) Writable() bool {
	switch b {
	case BudgetDeadline, BudgetStall, BudgetIdle, BudgetOutput, BudgetContext, BudgetTokens,
		BudgetCost, BudgetTurns, BudgetSpend, BudgetChildren, BudgetDepth, BudgetLeaves:
		return true
	}
	return false
}

// Unit names what a budget of this kind is measured in ("seconds", "tokens", "usd_micros", "turns" or "count").
func (b Budget) Unit() string {
	switch b {
	case BudgetDeadline, BudgetStall, BudgetIdle:
		return "seconds"
	case BudgetOutput, BudgetContext, BudgetTokens, BudgetContract:
		return "tokens"
	case BudgetCost, BudgetSpend:
		return "usd_micros"
	case BudgetTurns:
		return "turns"
	case BudgetChildren, BudgetDepth, BudgetLeaves:
		return "count"
	}
	return ""
}

// BudgetSpec is the set of caps one dispatch runs under; a zero field means that cap is off.
type BudgetSpec struct {
	Deadline       time.Duration `json:"deadline,omitempty"`
	Stall          time.Duration `json:"stall,omitempty"`
	Idle           time.Duration `json:"idle,omitempty"`
	MaxOutputBytes int64         `json:"max_output_bytes,omitempty"`
	MaxContextPct  int           `json:"max_context_pct,omitempty"` // 1..100 of the launched window
	MaxTokens      int64         `json:"max_tokens,omitempty"`
	MaxCostMicros  MicroUSD      `json:"max_cost_micros,omitempty"`
	MaxTurns       int           `json:"max_turns,omitempty"`
	MaxChildren    int           `json:"max_children,omitempty"`
	MaxDepth       int           `json:"max_depth,omitempty"`
	MaxLeaves      int           `json:"max_leaves,omitempty"`
}

// IsZero reports that every cap is off.
func (s BudgetSpec) IsZero() bool { return s == BudgetSpec{} }
