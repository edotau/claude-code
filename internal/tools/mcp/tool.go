package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
)

// Tool wraps a discovered MCP server tool as a uniform capability.FunctionTool with JSON Schema metadata.
type Tool struct {
	session *sdkmcp.ClientSession
	def     *sdkmcp.Tool
	spec    capability.ToolSpec
	schema  map[string]any
}

// NewTool constructs a FunctionTool backed by an active MCP ClientSession and tool definition.
func NewTool(session *sdkmcp.ClientSession, def *sdkmcp.Tool) *Tool {
	return &Tool{
		session: session,
		def:     def,
		spec:    ToolToSpec(def),
		schema:  normalizeInputSchema(def),
	}
}

// DiscoverTools lists tools exposed by an active MCP session and wraps each as a capability.FunctionTool.
func DiscoverTools(ctx context.Context, session *sdkmcp.ClientSession) ([]capability.FunctionTool, error) {
	if session == nil {
		return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Message: "nil mcp session"}
	}
	var out []capability.FunctionTool
	for def, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, mapMCPError("", err)
		}
		if def != nil && strings.TrimSpace(def.Name) != "" {
			out = append(out, NewTool(session, def))
		}
	}
	return out, nil
}

// Name returns the MCP tool's canonical name.
func (t *Tool) Name() string { return t.spec.Name }

// Spec returns the capability metadata derived from the MCP tool definition and annotations.
func (t *Tool) Spec() capability.ToolSpec { return t.spec }

// InputSchema returns the JSON Schema advertised by the MCP server for this tool's arguments.
func (t *Tool) InputSchema() map[string]any { return t.schema }

// Call invokes the remote MCP tool over the active session and normalizes its response to map[string]any.
func (t *Tool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	if t == nil || t.session == nil || t.def == nil {
		return nil, &capability.ToolError{Code: capability.ErrUnavailable, Message: "mcp tool is not connected"}
	}
	if args == nil {
		args = map[string]any{}
	}
	res, err := t.session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      t.def.Name,
		Arguments: args,
	})
	if err != nil {
		return nil, mapMCPError(t.spec.Name, err)
	}
	return decodeMCPResult(t.spec.Name, res)
}

func decodeMCPResult(name string, res *sdkmcp.CallToolResult) (map[string]any, error) {
	if res == nil {
		return map[string]any{}, nil
	}
	if res.IsError {
		msg := extractContentText(res.Content)
		if msg == "" {
			if inner := res.GetError(); inner != nil {
				msg = inner.Error()
			} else {
				msg = "mcp tool reported an error"
			}
		}
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: name, Message: msg}
	}
	if res.StructuredContent != nil {
		return coerceObject(res.StructuredContent), nil
	}
	return decodeContentBlocks(res.Content), nil
}

func decodeContentBlocks(blocks []sdkmcp.Content) map[string]any {
	text := extractContentText(blocks)
	trimmed := strings.TrimSpace(text)
	if len(blocks) == 1 && strings.HasPrefix(trimmed, "{") {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed != nil {
			return parsed
		}
	}
	if len(blocks) == 0 {
		return map[string]any{}
	}
	return map[string]any{"text": text, "content_count": len(blocks)}
}

func extractContentText(blocks []sdkmcp.Content) string {
	var parts []string
	for _, blk := range blocks {
		if tc, ok := blk.(*sdkmcp.TextContent); ok && tc != nil {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func coerceObject(val any) map[string]any {
	if m, ok := val.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return map[string]any{"result": val}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{"result": val}
	}
	return m
}

func normalizeInputSchema(def *sdkmcp.Tool) map[string]any {
	if def == nil || def.InputSchema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if m, ok := def.InputSchema.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(def.InputSchema)
	if err != nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return m
}

func mapMCPError(tool string, err error) error {
	code := capability.ErrExecute
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = capability.ErrTimeout
	case errors.Is(err, context.Canceled):
		code = capability.ErrTransient
	default:
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "not found") || strings.Contains(msg, "unknown tool") {
			code = capability.ErrNotFound
		} else if strings.Contains(msg, "closed") || strings.Contains(msg, "eof") || strings.Contains(msg, "connection") {
			code = capability.ErrUnavailable
		}
	}
	return &capability.ToolError{Code: code, Tool: tool, Message: fmt.Sprintf("mcp: %v", err), Inner: err}
}
