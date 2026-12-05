package mcp

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
)

func TestServerConfigValidationAndClone(t *testing.T) {
	src := capability.Capability{
		ID:      "docs",
		Command: "mcp-docs",
		Args:    []string{"--stdio"},
		Env:     map[string]string{"MODE": "read"},
	}
	cfg := FromCapability(src)
	src.Args[0] = "mutated"
	src.Env["MODE"] = "mutated"
	if cfg.Args[0] != "--stdio" || cfg.Env["MODE"] != "read" {
		t.Fatalf("FromCapability aliased caller slices or maps: %+v", cfg)
	}

	if got := (ServerConfig{URL: "http://127.0.0.1:8080"}).ResolvedTransport(); got != capability.TransportHTTP {
		t.Fatalf("URL-only ResolvedTransport() = %q, want http", got)
	}
	if got := (ServerConfig{Transport: " SSE "}).ResolvedTransport(); got != capability.TransportSSE {
		t.Fatalf("normalized ResolvedTransport() = %q, want sse", got)
	}
	if got := (ServerConfig{}).EffectiveTimeout(); got != DefaultTimeout {
		t.Fatalf("zero EffectiveTimeout() = %v, want %v", got, DefaultTimeout)
	}
	if got := (ServerConfig{Timeout: 2 * time.Second}).EffectiveTimeout(); got != 2*time.Second {
		t.Fatalf("custom EffectiveTimeout() = %v, want 2s", got)
	}

	for _, c := range []ServerConfig{
		{Command: "mcp-server"},
		{URL: "http://127.0.0.1:8080/mcp"},
		{Transport: "sse", URL: "http://127.0.0.1:8080/sse"},
	} {
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", c, err)
		}
	}
	for _, c := range []ServerConfig{
		{},
		{Transport: "grpc", URL: "http://127.0.0.1:8080"},
		{Transport: "http"},
		{Transport: "sse"},
	} {
		if err := c.Validate(); err == nil {
			t.Fatalf("Validate(%+v) = nil, want error", c)
		}
	}
}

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

func TestProbeRejectsInvalidConfigs(t *testing.T) {
	res := ProbeStdio(context.Background(), ServerConfig{Name: "remote", Transport: "http", URL: "http://127.0.0.1:1"})
	if res.OK || res.Name != "remote" || res.Error == "" {
		t.Fatalf("ProbeStdio(http) = %+v, want error", res)
	}
	res = Probe(context.Background(), ServerConfig{Name: "broken", Transport: "http"})
	if res.OK || res.Name != "broken" || res.Error == "" {
		t.Fatalf("Probe(missing url) = %+v, want error", res)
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

func TestConnectStdioSurvivesHandshakeCancel(t *testing.T) {
	cfg := ServerConfig{
		Name:      "mcp:helper",
		Transport: "stdio",
		Command:   os.Args[0],
		Args:      []string{"-test.run=^TestHelperStdioMCPServer$"},
		Env:       map[string]string{"MCP_STDIO_HELPER": "1"},
		Timeout:   5 * time.Second,
	}
	connCtx, cancel := context.WithTimeout(t.Context(), cfg.EffectiveTimeout())
	sess, err := Connect(connCtx, cfg)
	cancel() // Canceling handshake ctx must not kill the live stdio subprocess.
	if err != nil {
		t.Fatalf("Connect(stdio): %v", err)
	}
	defer func() { _ = sess.Close() }()
	tools, err := DiscoverTools(t.Context(), sess)
	if err != nil || len(tools) != 1 || tools[0].Name() != "stdio_ping" {
		t.Fatalf("DiscoverTools after handshake cancel = (%d, %v)", len(tools), err)
	}
	out, err := tools[0].Call(t.Context(), map[string]any{"val": "alive"})
	if err != nil || out["pong"] != "alive" {
		t.Fatalf("Call(stdio_ping) = (%v, %v)", out, err)
	}
}
