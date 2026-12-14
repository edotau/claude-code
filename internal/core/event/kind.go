// Package event defines hook inputs, non-blocking decisions and versioned public stream carriers.
package event

import "slices"

// HookEvent is an agent hook event name; unknown names can still be retained by HookInput.
type HookEvent string

// Hook events handled by the harness.
const (
	SessionStart       HookEvent = "SessionStart"
	UserPromptSubmit   HookEvent = "UserPromptSubmit"
	PreToolUse         HookEvent = "PreToolUse"
	PostToolUse        HookEvent = "PostToolUse"
	PostToolUseFailure HookEvent = "PostToolUseFailure"
	SubagentStart      HookEvent = "SubagentStart"
	SubagentStop       HookEvent = "SubagentStop"
	PreCompact         HookEvent = "PreCompact"
	Stop               HookEvent = "Stop"
	SessionEnd         HookEvent = "SessionEnd"
	Notification       HookEvent = "Notification"
	// InstructionsLoaded is observe-only: the host tells which instruction file it loaded itself, and why.
	InstructionsLoaded HookEvent = "InstructionsLoaded"
)

// Known lists every event in canonical order: the one list names resolve against and .hookd prints from.
func (HookEvent) Known() []HookEvent {
	return []HookEvent{
		SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure,
		SubagentStart, SubagentStop, PreCompact, Stop, SessionEnd, Notification, InstructionsLoaded,
	}
}

// IsValid reports a known event; lenient decoding does not reject unknown future events.
func (e HookEvent) IsValid() bool {
	return slices.Contains(e.Known(), e)
}
