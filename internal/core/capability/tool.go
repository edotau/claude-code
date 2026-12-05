package capability

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/memo"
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

// CallFunc is the low-level invocation function wrapped by toolset middleware.
type CallFunc func(ctx context.Context, name string, args map[string]any) (map[string]any, error)

// Middleware wraps a CallFunc to add timeouts, retries, caching, or observability.
type Middleware func(next CallFunc) CallFunc

// PromptCaller invokes a configured model/agent with a system prompt and user input.
type PromptCaller interface {
	Prompt(ctx context.Context, systemPrompt, input string) (string, error)
}

// StreamingPromptCaller extends PromptCaller with incremental text delta callbacks.
type StreamingPromptCaller interface {
	PromptCaller
	PromptStream(ctx context.Context, systemPrompt, input string, onDelta func(string)) (string, error)
}

// HandlerCapabilities bundles the LLM, tools, and memory handles injected into custom handlers.
// Memory is the single source of truth; call WorkingMemory() to access session-scoped writes when supported.
type HandlerCapabilities struct {
	LLM       PromptCaller
	Tools     ToolInvoker
	Memory    memo.Store
	SessionID string
}

// WorkingMemory returns the injected Memory store as a memo.WorkingStore when supported; nil-safe on c.
func (c *HandlerCapabilities) WorkingMemory() (memo.WorkingStore, bool) {
	if c == nil || c.Memory == nil {
		return nil, false
	}
	ws, ok := c.Memory.(memo.WorkingStore)
	return ws, ok
}

// HandlerFunc is a composable custom handler receiving input and structured runtime capabilities.
type HandlerFunc func(ctx context.Context, input string, caps *HandlerCapabilities) (string, error)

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
