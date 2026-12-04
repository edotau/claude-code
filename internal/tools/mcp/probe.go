package mcp

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

// ProbeResult captures the outcome and latency of an MCP server health check.
type ProbeResult struct {
	Name      string   `json:"name"`
	OK        bool     `json:"ok"`
	ToolCount int      `json:"tool_count"`
	Tools     []string `json:"tools,omitempty"`
	LatencyMS int64    `json:"latency_ms"`
	Error     string   `json:"error,omitempty"`
}

// ProbeStdio spawns a stdio MCP server, runs initialize and tools/list with a timeout, and closes cleanly.
func ProbeStdio(ctx context.Context, cfg ServerConfig) ProbeResult {
	if cfg.Transport == "" {
		cfg.Transport = string(capability.TransportStdio)
	}
	if cfg.ResolvedTransport() != capability.TransportStdio {
		return ProbeResult{
			Name:  cfg.Name,
			Error: "probe requires stdio transport",
		}
	}
	return Probe(ctx, cfg)
}

// Probe connects to an MCP server, lists its tools within the configured timeout, and records health metrics.
func Probe(ctx context.Context, cfg ServerConfig) ProbeResult {
	start := time.Now()
	specs, err := ListTools(ctx, cfg)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return ProbeResult{
			Name:      cfg.Name,
			LatencyMS: latency,
			Error:     err.Error(),
		}
	}
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	return ProbeResult{
		Name:      cfg.Name,
		OK:        true,
		ToolCount: len(names),
		Tools:     names,
		LatencyMS: latency,
	}
}
