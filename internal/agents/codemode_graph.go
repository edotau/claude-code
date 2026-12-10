package agents

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

type mcpGraphSliceArgs struct {
	Targets      []string `json:"targets,omitempty" jsonschema:"file:line, file:start-end, file#Lline, file#Symbol, file, symbol names, or path scopes with grep"`
	Grep         string   `json:"grep,omitempty" jsonschema:"Search pattern whose matching enclosing declarations are sliced in one call"`
	FixedStrings bool     `json:"fixed_strings,omitempty" jsonschema:"Treat grep pattern as a literal string"`
	Root         string   `json:"root,omitempty" jsonschema:"Optional repository root directory (default: current repo)"`
	Callers      int      `json:"callers,omitempty" jsonschema:"Maximum direct callers per symbol (default 5)"`
	NoCallers    bool     `json:"no_callers,omitempty" jsonschema:"Omit direct caller spans"`
	MaxLines     int      `json:"max_lines,omitempty" jsonschema:"Maximum lines per sliced body (default 160, -1 unbounded)"`
	ContextLines int      `json:"context_lines,omitempty" jsonschema:"Fallback context radius for non-declaration lines (default 15)"`
	Tests        bool     `json:"tests,omitempty" jsonschema:"Include test symbols and test callers"`
	Limit        int      `json:"limit,omitempty" jsonschema:"Maximum slices returned (default 200, 12 for grep, -1 unbounded)"`
}

// registerCodemodeGraphTools mounts direct in-process graph_slice on the harness Meta-MCP server.
func registerCodemodeGraphTools(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        graphserve.ToolSlice,
		Description: "Extract complete enclosing Go/Python/TS/Markdown declaration bodies plus direct caller spans in one call.",
		Annotations: readOnlyToolAnn("Slice Declarations and Callers"),
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpGraphSliceArgs) (*mcp.CallToolResult, graph.Result, error) {
		res, err := execCodemodeSlice(ctx, in)
		if err != nil {
			return nil, graph.Result{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: graphserve.Format(res)}},
		}, res, nil
	})
}

func execCodemodeSlice(ctx context.Context, in mcpGraphSliceArgs) (graph.Result, error) {
	q := graph.Query{
		Op:           graph.OpSlice,
		Root:         paths.RepoRootOrDir(in.Root),
		Targets:      in.Targets,
		Grep:         in.Grep,
		FixedStrings: in.FixedStrings,
		Callers:      in.Callers,
		NoCallers:    in.NoCallers,
		MaxLines:     in.MaxLines,
		ContextLines: in.ContextLines,
		Tests:        in.Tests,
		Limit:        in.Limit,
		ReadOnlySync: true,
	}
	return codegraph.NewService(paths.StateDir()).Query(ctx, q)
}

func (h *codemodeHub) handleRPCSlice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mcpGraphSliceArgs
	if err := json.NewDecoder(io.LimitReader(r.Body, codemodeRPCBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := execCodemodeSlice(r.Context(), req)
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, res)
}
