package browser

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
)

const (
	// ToolNameStatus lists installed browsers detected on the host.
	ToolNameStatus = "browser.status"
	// ToolNameProbe checks whether a local Chrome DevTools Protocol port is reachable.
	ToolNameProbe = "browser.probe"
	// ToolNameOpen launches a URL in the detected or requested browser.
	ToolNameOpen = "browser.open"
)

// StatusTool adapts Detect to capability.FunctionTool.
type StatusTool struct{}

// NewStatusTool constructs the browser.status FunctionTool.
func NewStatusTool() StatusTool { return StatusTool{} }

func (StatusTool) Name() string { return ToolNameStatus }

func (StatusTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameStatus,
		Description: "list installed browsers detected on this host",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (StatusTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (StatusTool) Call(ctx context.Context, _ map[string]any) (map[string]any, error) {
	items := Detect(ctx)
	if items == nil {
		items = []Info{}
	}
	return encodeBrowserResult(ToolNameStatus, map[string]any{"browsers": items, "count": len(items)})
}

// ProbeTool adapts ProbeCDP to capability.FunctionTool.
type ProbeTool struct{}

// NewProbeTool constructs the browser.probe FunctionTool.
func NewProbeTool() ProbeTool { return ProbeTool{} }

func (ProbeTool) Name() string { return ToolNameProbe }

func (ProbeTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameProbe,
		Description: "probe the local browser DevTools CDP endpoint",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (ProbeTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"port": map[string]any{"type": "integer", "description": "DevTools CDP port (defaults to env or 9222)"},
		},
	}
}

func (ProbeTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Port int `json:"port"`
	}
	if err := decodeBrowserArgs(ToolNameProbe, args, &in); err != nil {
		return nil, err
	}
	port := in.Port
	if port <= 0 {
		port = CDPPortFromEnv()
	}
	ver, ok := ProbeCDP(ctx, port)
	return encodeBrowserResult(ToolNameProbe, map[string]any{"port": port, "available": ok, "version": ver})
}

// OpenTool adapts OpenURL to capability.FunctionTool.
type OpenTool struct{}

// NewOpenTool constructs the browser.open FunctionTool.
func NewOpenTool() OpenTool { return OpenTool{} }

func (OpenTool) Name() string { return ToolNameOpen }

func (OpenTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameOpen,
		Description: "open a URL in an installed browser",
		Access:      capability.AccessExec,
		Idempotent:  false,
	}
}

func (OpenTool) InputSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"url"},
		"properties": map[string]any{
			"url":     map[string]any{"type": "string", "description": "URL to open"},
			"browser": map[string]any{"type": "string", "description": "optional browser executable or name"},
		},
	}
}

func (OpenTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		URL     string `json:"url"`
		Browser string `json:"browser"`
	}
	if err := decodeBrowserArgs(ToolNameOpen, args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.URL) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameOpen, Message: "missing required argument 'url'",
		}
	}
	if err := OpenURL(ctx, in.URL, in.Browser); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameOpen, Message: err.Error(), Inner: err}
	}
	return map[string]any{"opened": true, "url": in.URL}, nil
}

func decodeBrowserArgs(tool string, args map[string]any, dst any) error {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "encode args", Inner: err}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "decode args", Inner: err}
	}
	return nil
}

func encodeBrowserResult(tool string, val any) (map[string]any, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "encode result", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "decode result", Inner: err}
	}
	return out, nil
}
