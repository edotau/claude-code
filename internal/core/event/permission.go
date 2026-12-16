package event

import (
	"context"
	"strings"
)

// PermissionSchema versions PermissionDecision.
const PermissionSchema = 1

// ScanGateEnv and ScanGateAltEnv configure whether and how the PreToolUse scan gate runs.
const (
	ScanGateEnv    = "SCAN_GATE"
	ScanGateAltEnv = "CLAUDE_CODE_SCAN_GATE"
)

// ReadOnlyEnv set to 1 in a dispatch's environment makes the scan gate refuse every write the call would make.
const ReadOnlyEnv = "CLAUDE_CODE_READ_ONLY"

// ScanGateMode selects the PreToolUse scan gate policy; empty normalizes to ScanGateAuto.
type ScanGateMode string

// Supported PreToolUse scan gate modes.
const (
	ScanGateAuto   ScanGateMode = "auto"
	ScanGateOn     ScanGateMode = "on"
	ScanGateStrict ScanGateMode = "strict"
	ScanGateOff    ScanGateMode = "off"
)

// Normalize maps aliases ("default-gate", "1", "true", "0", "false", "force-ask") onto the four canonical modes.
func (m ScanGateMode) Normalize() (ScanGateMode, bool) {
	switch strings.ToLower(strings.TrimSpace(string(m))) {
	case "", string(ScanGateAuto), "auto-gate":
		return ScanGateAuto, true
	case string(ScanGateOn), "default", "default-gate", "1", "true":
		return ScanGateOn, true
	case string(ScanGateStrict), "strict-gate", "force-ask", "force_ask":
		return ScanGateStrict, true
	case string(ScanGateOff), "0", "false", "none", "disabled":
		return ScanGateOff, true
	default:
		return "", false
	}
}

// IsValid reports whether m (or its normalized alias) is a supported scan gate mode.
func (m ScanGateMode) IsValid() bool {
	_, ok := m.Normalize()
	return ok
}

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

// PermissionDecision is the one hook output that can stop or prompt a tool call; Explicit allows go to every agent.
type PermissionDecision struct {
	Schema   int               `json:"schema"`
	Verdict  PermissionVerdict `json:"verdict"`
	Explicit bool              `json:"explicit,omitempty"`
	ForceAsk bool              `json:"force_ask,omitempty"`
	Gate     string            `json:"gate,omitempty"`
	Rule     string            `json:"rule,omitempty"`
	Reason   string            `json:"reason,omitempty"`
	Skipped  []string          `json:"skipped,omitempty"`
}

// HookScanner is the single source of verdicts: a runner holds at most one, and a HookHandler can return none.
type HookScanner interface {
	Name() string
	Scan(ctx context.Context, in HookInput) (PermissionDecision, error)
}
