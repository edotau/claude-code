package msg

import (
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// StreamEventKind describes a neutral stream transition.
type StreamEventKind string

const (
	EventMessageStart  StreamEventKind = "message_start"
	EventContentStart  StreamEventKind = "content_start"
	EventTextDelta     StreamEventKind = "text_delta"
	EventThinkingDelta StreamEventKind = "thinking_delta"
	EventToolCallStart StreamEventKind = "tool_call_start"
	EventToolCallDelta StreamEventKind = "tool_call_delta"
	EventContentStop   StreamEventKind = "content_stop"
	EventUsage         StreamEventKind = "usage"
	EventMessageDelta  StreamEventKind = "message_delta"
	EventMessageStop   StreamEventKind = "message_stop"
	EventError         StreamEventKind = "error"
)

// StreamEvent carries incremental content; usage is a snapshot, not an amount to add to earlier snapshots.
type StreamEvent struct {
	Kind       StreamEventKind
	Index      int
	ID         string
	Model      route.ModelID
	Text       string
	Thinking   string
	Signature  string
	ToolCallID string
	ToolName   string
	ArgsDelta  string
	StopReason StopReason
	Usage      *meter.Usage
	Error      string
}
