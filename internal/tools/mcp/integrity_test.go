package mcp

import (
	"context"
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
