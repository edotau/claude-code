// Package event defines hook inputs, non-blocking decisions and versioned public stream carriers.
package event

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
	Notification       HookEvent = "Notification"
	// InstructionsLoaded is observe-only: the host tells which instruction file it loaded itself, and why.
	InstructionsLoaded HookEvent = "InstructionsLoaded"
)

// IsValid reports a known event; lenient decoding does not reject unknown future events.
func (e HookEvent) IsValid() bool {
	switch e {
	case SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure,
		SubagentStart, SubagentStop, PreCompact, Stop, Notification, InstructionsLoaded:
		return true
	}
	return false
}
