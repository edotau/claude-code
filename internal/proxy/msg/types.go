// Package msg defines the neutral, in-memory model used by the proxy wire codecs.
package msg

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// Role identifies the author of a conversation turn.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartKind identifies the payload of a content part.
type PartKind string

const (
	PartText       PartKind = "text"
	PartThinking   PartKind = "thinking"
	PartImage      PartKind = "image"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
	PartRaw        PartKind = "raw"
)

// ContentPart retains wire-only data in Raw, a codec-owned {wire, value} envelope.
type ContentPart struct {
	Kind         PartKind
	Text         string
	Thinking     string
	Signature    string
	MediaType    string
	Data         string
	URL          string
	ToolCallID   string
	ToolName     string
	Arguments    json.RawMessage
	IsError      bool
	CacheControl string
	Raw          json.RawMessage
}

// Message preserves the order of its content parts.
type Message struct {
	Role  Role
	Parts []ContentPart
}

// Request retains unknown top-level keys under Extra["<wire>.<key>"].
type Request struct {
	Model       route.ModelID
	System      []ContentPart
	Messages    []Message
	Tools       []ToolDef
	ToolChoice  *ToolChoice
	MaxTokens   int
	Temperature *float64
	TopP        *float64
	Stop        []string
	Stream      bool
	Thinking    *ThinkingConfig
	Metadata    map[string]string
	Extra       map[string]json.RawMessage
}

// StopReason describes why the model stopped producing output.
type StopReason string

const (
	StopEndTurn       StopReason = "end_turn"
	StopMaxTokens     StopReason = "max_tokens"
	StopToolUse       StopReason = "tool_use"
	StopSequence      StopReason = "stop_sequence"
	StopContentFilter StopReason = "content_filter"
	StopError         StopReason = "error"
)

// Response retains the original response in a codec-owned {wire, value} Raw envelope.
type Response struct {
	ID         string
	Model      route.ModelID
	Parts      []ContentPart
	StopReason StopReason
	Usage      meter.Usage
	Raw        json.RawMessage
}
