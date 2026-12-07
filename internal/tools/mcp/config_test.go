package mcp

import (
	"testing"
	"time"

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
