package mcp

import (
	"context"
	"os"
	"testing"
	"time"
)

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
