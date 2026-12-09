package event

import "context"

// PermissionSchema versions PermissionDecision.
const PermissionSchema = 1

// PermissionVerdict is what the owner's settings.json lists say about one tool call.
type PermissionVerdict string

// The three verdicts, one per settings.json list; a call no row names gets VerdictAllow with an empty Rule.
const (
	VerdictAllow PermissionVerdict = "allow"
	VerdictAsk   PermissionVerdict = "ask"
	VerdictDeny  PermissionVerdict = "deny"
)

// IsValid reports one of the three verdicts.
func (v PermissionVerdict) IsValid() bool {
	return v == VerdictAllow || v == VerdictAsk || v == VerdictDeny
}

// PermissionDecision is the one hook output that can stop or prompt a tool call; it always cites its row.
type PermissionDecision struct {
	Schema  int               `json:"schema"`
	Verdict PermissionVerdict `json:"verdict"`
	// Explicit marks an allow the owner compiled in: it is written to every agent, Claude included.
	Explicit bool     `json:"explicit,omitempty"`
	Gate     string   `json:"gate,omitempty"`    // the named gate that decided, e.g. default-gate
	Rule     string   `json:"rule,omitempty"`    // the settings.json row as written; "" when no row matched
	Reason   string   `json:"reason,omitempty"`  // one line for the agent and the owner
	Skipped  []string `json:"skipped,omitempty"` // rows the source could not judge, so they were not applied
}

// HookScanner is the single source of verdicts: a runner holds at most one, and a HookHandler can return none.
type HookScanner interface {
	Name() string
	Scan(ctx context.Context, in HookInput) (PermissionDecision, error)
}
