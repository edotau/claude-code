package capability

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// ToolSpec describes one tool's effects; idempotence does not imply read-only access or TTL cacheability.
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Access      Access `json:"access"`
	Idempotent  bool   `json:"idempotent"`
	Cacheable   bool   `json:"cacheable,omitempty"`
}

// Capability is a vendor-neutral declaration; commands and checks are data, never executed by core.
type Capability struct {
	ID        string            `json:"id"`
	Kind      Kind              `json:"kind"`
	Summary   string            `json:"summary,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Check     []string          `json:"check,omitempty"`
	URL       string            `json:"url,omitempty"`
	Transport Transport         `json:"transport,omitempty"`
	Env       map[string]string `json:"env,omitempty"` // non-secret values or vault references, never credential bytes
	Tools     []ToolSpec        `json:"tools,omitempty"`
	Runners   []route.Runner    `json:"runners,omitempty"` // empty uses kind defaults; explicit lists replace defaults
	Agents    []route.AgentID   `json:"agents,omitempty"`  // empty applies to all canonical agents
	Access    Access            `json:"access"`
	Enabled   bool              `json:"enabled"`
}

// AppliesTo selects enabled declarations for concrete execution targets; it never consults ambient configuration.
func (c Capability) AppliesTo(agent route.AgentID, runner route.Runner) bool {
	if !c.Enabled || !c.Kind.Valid() || !agent.Valid() || !runner.Valid() {
		return false
	}
	if len(c.Agents) > 0 && !slices.Contains(c.Agents, agent) {
		return false
	}
	if len(c.Runners) > 0 {
		return slices.Contains(c.Runners, runner)
	}
	return c.Kind.defaultRunner(runner)
}

// SecretPrefix marks an Env value that names a vault secret (`@secret:<NAME>`) instead of holding a value.
const SecretPrefix = "@secret:"

// SecretRefs maps each Env name whose value is a vault reference to the secret's name; values never appear here.
func (c Capability) SecretRefs() map[string]string {
	var refs map[string]string
	for env, v := range c.Env {
		if name, ok := strings.CutPrefix(v, SecretPrefix); ok && name != "" {
			if refs == nil {
				refs = map[string]string{}
			}
			refs[env] = name
		}
	}
	return refs
}

// DefaultMCPTimeout bounds MCP session initialization and tool discovery when MCPServer.Timeout is unset.
const DefaultMCPTimeout = 10 * time.Second

// MCPServer describes how to connect to an MCP server over stdio, streamable HTTP, or SSE.
type MCPServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	URL       string            `json:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Timeout   time.Duration     `json:"timeout,omitempty"`
}

// MCPServerFrom builds an MCPServer from c without aliasing slices or maps.
func (c Capability) MCPServer() MCPServer {
	return MCPServer{
		Name:      c.ID,
		Transport: string(c.Transport),
		Command:   c.Command,
		Args:      slices.Clone(c.Args),
		URL:       c.URL,
		Env:       maps.Clone(c.Env),
	}
}

// ResolvedTransport normalizes the configured transport, defaulting to stdio or http based on URL presence.
func (cfg MCPServer) ResolvedTransport() Transport {
	raw := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if raw == "" {
		if strings.TrimSpace(cfg.URL) != "" && strings.TrimSpace(cfg.Command) == "" {
			return TransportHTTP
		}
		return TransportStdio
	}
	return Transport(raw)
}

// EffectiveTimeout returns the configured timeout or DefaultMCPTimeout when non-positive.
func (cfg MCPServer) EffectiveTimeout() time.Duration {
	if cfg.Timeout > 0 {
		return cfg.Timeout
	}
	return DefaultMCPTimeout
}

// Validate checks that the server transport and target endpoint or command are well-formed.
func (cfg MCPServer) Validate() error {
	transport := cfg.ResolvedTransport()
	if !transport.Valid() {
		return fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}
	switch transport {
	case TransportStdio:
		if strings.TrimSpace(cfg.Command) == "" {
			return errors.New("stdio mcp server requires a command")
		}
	case TransportHTTP, TransportSSE:
		if strings.TrimSpace(cfg.URL) == "" {
			return fmt.Errorf("%s mcp server requires a url", transport)
		}
	}
	return nil
}
