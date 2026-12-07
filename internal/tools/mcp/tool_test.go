package mcp

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolToSpec(t *testing.T) {
	if got := ToolToSpec(nil); got != (capability.ToolSpec{}) {
		t.Fatalf("ToolToSpec(nil) = %+v, want zero", got)
	}
	ro := ToolToSpec(&sdkmcp.Tool{
		Name:        "search",
		Annotations: &sdkmcp.ToolAnnotations{Title: "Search Docs", ReadOnlyHint: true},
	})
	if ro.Access != capability.AccessRead || !ro.Idempotent || ro.Description != "Search Docs" {
		t.Fatalf("read-only ToolToSpec = %+v", ro)
	}
	wr := ToolToSpec(&sdkmcp.Tool{
		Name:        "put_item",
		Title:       "Put Item",
		Annotations: &sdkmcp.ToolAnnotations{IdempotentHint: true},
	})
	if wr.Access != capability.AccessWrite || !wr.Idempotent || wr.Description != "Put Item" {
		t.Fatalf("idempotent write ToolToSpec = %+v", wr)
	}
	verifyInMemoryMCPTools(t)
}

func verifyInMemoryMCPTools(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-srv", Version: "1.0.0"}, nil)
	type echoIn struct {
		Text string `json:"text"`
		Fail bool   `json:"fail,omitempty"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "echo",
		Description: "echo input text",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in echoIn) (*sdkmcp.CallToolResult, map[string]any, error) {
		if in.Fail {
			return &sdkmcp.CallToolResult{
				IsError: true,
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "boom"}},
			}, nil, nil
		}
		return nil, map[string]any{"echo": in.Text}, nil
	})
	st, ct := sdkmcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-cli", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	tools, err := DiscoverTools(ctx, cs)
	if err != nil || len(tools) != 1 || tools[0].Name() != "echo" {
		t.Fatalf("DiscoverTools = (%d, %v)", len(tools), err)
	}
	sp, ok := tools[0].(capability.SchemaProvider)
	if !ok || sp.InputSchema()["type"] != "object" {
		t.Fatalf("InputSchema missing or invalid: %v", sp.InputSchema())
	}
	out, err := tools[0].Call(ctx, map[string]any{"text": "hello"})
	if err != nil || out["echo"] != "hello" {
		t.Fatalf("Call(echo) = (%v, %v)", out, err)
	}
	_, err = tools[0].Call(ctx, map[string]any{"text": "x", "fail": true})
	var te *capability.ToolError
	if !errors.As(err, &te) || te.Code != capability.ErrExecute || te.Message != "boom" {
		t.Fatalf("error Call = %v, want ToolError(ErrExecute, boom)", err)
	}
}

func TestHelperStdioMCPServer(t *testing.T) {
	if os.Getenv("MCP_STDIO_HELPER") != "1" {
		return
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "stdio-helper", Version: "1.0.0"}, nil)
	type pingIn struct {
		Val string `json:"val"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "stdio_ping", Description: "ping"},
		func(_ context.Context, _ *sdkmcp.CallToolRequest, in pingIn) (*sdkmcp.CallToolResult, map[string]any, error) {
			return nil, map[string]any{"pong": in.Val}, nil
		})
	_ = srv.Run(context.Background(), &sdkmcp.StdioTransport{})
	os.Exit(0)
}
