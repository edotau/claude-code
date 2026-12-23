package capability

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/edotau/claude-code/internal/core/status"
)

// FunctionTool is the uniform callable contract every harness tool implements.
type FunctionTool interface {
	Name() string
	Spec() ToolSpec
	Call(ctx context.Context, args map[string]any) (map[string]any, error)
}

// SchemaProvider is optionally implemented by a FunctionTool that exposes a JSON Schema for its arguments.
type SchemaProvider interface {
	InputSchema() map[string]any
}

// ToolInvoker executes a registered FunctionTool by name with JSON-serializable arguments.
type ToolInvoker interface {
	CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, error)
}

// ErrorCode classifies a structured tool failure for programmatic handling and retry decisions.
type ErrorCode string

// Standard tool error codes.
const (
	ErrNotFound    ErrorCode = "tool_not_found"
	ErrInvalidArgs ErrorCode = "tool_invalid_args"
	ErrExecute     ErrorCode = "tool_execute"
	ErrTimeout     ErrorCode = "tool_timeout"
	ErrAuth        ErrorCode = "tool_auth"
	ErrRateLimit   ErrorCode = "tool_rate_limit"
	ErrTransient   ErrorCode = "tool_transient"
	ErrUnavailable ErrorCode = "tool_unavailable"
)

// ToolError is a structured, inspectable tool failure carrying code, suggestion, and retryability.
type ToolError struct {
	Code       ErrorCode      `json:"code"`
	Tool       string         `json:"tool,omitempty"`
	Message    string         `json:"message"`
	Suggestion string         `json:"suggestion,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
	Inner      error          `json:"-"`
}

// Error formats the structured error concisely without exposing secrets.
func (e *ToolError) Error() string {
	if e == nil {
		return ""
	}
	prefix := string(e.Code)
	if e.Tool != "" {
		prefix = e.Tool + " (" + prefix + ")"
	}
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", prefix, e.Message)
	}
	if e.Inner != nil {
		return fmt.Sprintf("%s: %v", prefix, e.Inner)
	}
	return prefix
}

// Unwrap returns the underlying error for errors.Is / errors.As traversal.
func (e *ToolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Inner
}

// Retryable reports whether retrying the same tool call may succeed.
func (e *ToolError) Retryable() bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case ErrTimeout, ErrRateLimit, ErrTransient:
		return true
	}
	return false
}

// Fatal reports a non-retryable tool failure.
func (e *ToolError) Fatal() bool { return e != nil && !e.Retryable() }

// ErrorKind maps the tool error code onto the harness's canonical status.ErrorKind.
func (e *ToolError) ErrorKind() status.ErrorKind {
	if e == nil {
		return ""
	}
	switch e.Code {
	case ErrAuth:
		return status.ErrAuth
	case ErrRateLimit:
		return status.ErrRateLimit
	case ErrTimeout:
		return status.ErrTimeout
	case ErrTransient, ErrUnavailable:
		return status.ErrTransient
	case ErrInvalidArgs:
		return status.ErrUsage
	default:
		return status.ErrFatal
	}
}

// ToolCodec converts between the loose objects of the tool it names and typed Go values.
type ToolCodec string

// DecodeArgs maps a tool call's loose arguments onto dst, reporting a mismatch as invalid arguments.
func (t ToolCodec) DecodeArgs(args map[string]any, dst any) error {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &ToolError{Code: ErrInvalidArgs, Tool: string(t), Message: "encode args", Inner: err}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &ToolError{Code: ErrInvalidArgs, Tool: string(t), Message: "decode args", Inner: err}
	}
	return nil
}

// EncodeResult maps a typed tool result onto the loose object a FunctionTool returns.
func (t ToolCodec) EncodeResult(val any) (map[string]any, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, &ToolError{Code: ErrExecute, Tool: string(t), Message: "encode result", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &ToolError{Code: ErrExecute, Tool: string(t), Message: "decode result", Inner: err}
	}
	return out, nil
}
