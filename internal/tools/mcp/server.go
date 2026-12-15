package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
)

// argumentError is how the SDK begins the reply to a call whose arguments do not match the tool's schema.
const argumentError = `validating "arguments"`

// NewServer builds a harness MCP server whose argument errors also list what the tool accepts.
func NewServer(name, version string) *sdkmcp.Server {
	s := sdkmcp.NewServer(&sdkmcp.Implementation{Name: name, Version: version}, nil)
	s.AddReceivingMiddleware(ExplainArguments)
	return s
}

// ExplainArguments adds what a tool accepts to the reply of a call whose arguments did not match its schema.
func ExplainArguments(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		out, err := next(ctx, method, req)
		call, isCall := req.(*sdkmcp.CallToolRequest)
		res, ok := out.(*sdkmcp.CallToolResult)
		if err != nil || !isCall || !ok || !res.IsError || len(res.Content) == 0 {
			return out, err
		}
		text, ok := res.Content[0].(*sdkmcp.TextContent)
		if !ok || !strings.HasPrefix(text.Text, argumentError) {
			return out, nil
		}
		listed, listErr := next(ctx, "tools/list", &sdkmcp.ListToolsRequest{Session: call.Session, Params: &sdkmcp.ListToolsParams{}})
		if tools, ok := listed.(*sdkmcp.ListToolsResult); ok && listErr == nil {
			for _, tool := range tools.Tools {
				if tool.Name == call.Params.Name {
					text.Text += "\n" + tool.Name + " accepts (* required): " + argumentShape(tool.InputSchema)
				}
			}
		}
		return out, nil
	}
}

// SchemaTool is a function tool that also declares its arguments.
type SchemaTool interface {
	capability.FunctionTool
	InputSchema() map[string]any
}

// AddFunctionTools serves harness function tools; a dot in a name becomes the underscore MCP clients accept.
func AddFunctionTools(s *sdkmcp.Server, tools ...SchemaTool) {
	for _, tool := range tools {
		s.AddTool(&sdkmcp.Tool{
			Name: strings.ReplaceAll(tool.Name(), ".", "_"), Description: tool.Spec().Description, InputSchema: tool.InputSchema(),
		}, func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			out := &sdkmcp.CallToolResult{}
			args, err := functionArguments(tool.InputSchema(), req.Params.Arguments)
			if err != nil {
				out.SetError(err)
				return out, nil
			}
			res, err := tool.Call(ctx, args)
			if err != nil {
				out.SetError(err)
				return out, nil
			}
			raw, err := json.Marshal(res)
			if err != nil {
				return nil, err
			}
			out.Content, out.StructuredContent = []sdkmcp.Content{&sdkmcp.TextContent{Text: string(raw)}}, res
			return out, nil
		})
	}
}

func functionArguments(schema map[string]any, raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("%s: %w", argumentError, err)
		}
	}
	known, _ := schema["properties"].(map[string]any)
	for name := range args {
		if known[name] == nil {
			return nil, fmt.Errorf("%s: unexpected argument %q", argumentError, name)
		}
	}
	return args, nil
}

// schemaNode is the part of a JSON schema that names a tool's arguments.
type schemaNode struct {
	Type       any                   `json:"type"`
	Properties map[string]schemaNode `json:"properties"`
	Required   []string              `json:"required"`
	Items      *schemaNode           `json:"items"`
}

func argumentShape(schema any) string {
	raw, err := json.Marshal(schema)
	var node schemaNode
	if err != nil || json.Unmarshal(raw, &node) != nil {
		return "{}"
	}
	return node.shape()
}

func (n schemaNode) shape() string {
	if n.Items != nil {
		return "[" + n.Items.shape() + "]"
	}
	if len(n.Properties) == 0 {
		return n.kind()
	}
	fields := make([]string, 0, len(n.Properties))
	for _, name := range slices.Sorted(maps.Keys(n.Properties)) {
		mark := ""
		if slices.Contains(n.Required, name) {
			mark = "*"
		}
		fields = append(fields, name+mark+": "+n.Properties[name].shape())
	}
	return "{" + strings.Join(fields, ", ") + "}"
}

func (n schemaNode) kind() string {
	switch t := n.Type.(type) {
	case string:
		return t
	case []any:
		for _, one := range t {
			if s, ok := one.(string); ok && s != "null" {
				return s
			}
		}
	}
	return "any"
}
