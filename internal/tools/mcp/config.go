// Package mcp provides reusable MCP client connections, tool discovery, and server health probes.
package mcp

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

// DefaultTimeout bounds MCP session initialization and tool discovery when ServerConfig.Timeout is unset.
const DefaultTimeout = 10 * time.Second

// ServerConfig describes how to connect to an MCP server over stdio, streamable HTTP, or SSE.
type ServerConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	URL       string            `json:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Timeout   time.Duration     `json:"timeout,omitempty"`
}

// FromCapability builds a ServerConfig from a capability declaration without aliasing slices or maps.
func FromCapability(cap capability.Capability) ServerConfig {
	return ServerConfig{
		Name:      cap.ID,
		Transport: string(cap.Transport),
		Command:   cap.Command,
		Args:      slices.Clone(cap.Args),
		URL:       cap.URL,
		Env:       maps.Clone(cap.Env),
	}
}

// ResolvedTransport normalizes the configured transport, defaulting to stdio or http based on URL presence.
func (cfg ServerConfig) ResolvedTransport() capability.Transport {
	raw := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if raw == "" {
		if strings.TrimSpace(cfg.URL) != "" && strings.TrimSpace(cfg.Command) == "" {
			return capability.TransportHTTP
		}
		return capability.TransportStdio
	}
	return capability.Transport(raw)
}

// EffectiveTimeout returns the configured timeout or DefaultTimeout when non-positive.
func (cfg ServerConfig) EffectiveTimeout() time.Duration {
	if cfg.Timeout > 0 {
		return cfg.Timeout
	}
	return DefaultTimeout
}

// Validate checks that the server transport and target endpoint or command are well-formed.
func (cfg ServerConfig) Validate() error {
	transport := cfg.ResolvedTransport()
	if !transport.Valid() {
		return fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}
	switch transport {
	case capability.TransportStdio:
		if strings.TrimSpace(cfg.Command) == "" {
			return errors.New("stdio mcp server requires a command")
		}
	case capability.TransportHTTP, capability.TransportSSE:
		if strings.TrimSpace(cfg.URL) == "" {
			return fmt.Errorf("%s mcp server requires a url", transport)
		}
	}
	return nil
}
