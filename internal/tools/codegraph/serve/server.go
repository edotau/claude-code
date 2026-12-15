// Package serve exposes the code graph's read-only queries as an MCP server over stdio.
package serve

import (
	"context"
	"errors"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
)

// Implementation name and version announced in the MCP initialize response.
const (
	ServerName    = "claude-code-graph"
	ServerVersion = "1.0.0"
)

// NewServer builds an MCP server with the graph tools; root is fixed here so callers cannot redirect queries.
func NewServer(root string, querier graph.Querier, middleware ...mcp.Middleware) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: ServerVersion}, nil)
	s.AddReceivingMiddleware(middleware...)
	registerTools(s, binder{root: root, querier: querier})
	return s
}

// RunStdio serves one MCP session until in reaches EOF and every reply is written, or ctx ends; in and out stay open.
func RunStdio(
	ctx context.Context, root string, querier graph.Querier, in io.Reader, out io.Writer, middleware ...mcp.Middleware,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	err := NewServer(root, querier, middleware...).Run(ctx, DrainTransport(ctx, in, out))
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// binder carries the fixed root and the querier into every tool handler.
type binder struct {
	root    string
	querier graph.Querier
}

// run pins root and read-only sync, so an MCP call never starts the Go type load, then renders both outputs.
func (b binder) run(ctx context.Context, q graph.Query) (*mcp.CallToolResult, graph.Result, error) {
	q.Root = b.root
	q.ReadOnlySync = true
	res, err := b.querier.Query(ctx, q)
	if err != nil {
		return nil, graph.Result{}, err
	}
	text := &mcp.TextContent{Text: Format(res)}
	return &mcp.CallToolResult{Content: []mcp.Content{text}}, res, nil
}

// readOnly is the annotation set every graph tool carries: no effect outside the tool's own index.
func readOnly(title string) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		IdempotentHint:  true,
		DestructiveHint: &no,
		OpenWorldHint:   &no,
	}
}
