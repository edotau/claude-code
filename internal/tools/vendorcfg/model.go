// Package vendorcfg maps one neutral Config to each agent's config file, splicing edits so user bytes survive.
package vendorcfg

import (
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// Schema is the version of the neutral Config layout.
const Schema = 1

const (
	transportStdio = string(capability.TransportStdio)
	transportHTTP  = string(capability.TransportHTTP)
	transportSSE   = string(capability.TransportSSE)
)

// Config is the vendor-neutral configuration; secrets appear only as env-variable names, never as values.
type Config struct {
	Schema         int                   `json:"schema"`
	Agent          route.AgentID         `json:"agent,omitempty"` // the codec that decoded it; "pi" for the pi runner
	Model          route.ModelID         `json:"model,omitempty"`
	Effort         route.Effort          `json:"effort,omitempty"`
	Provider       route.ProviderID      `json:"provider,omitempty"` // the vendor's name for the endpoint, as written
	BaseURL        string                `json:"base_url,omitempty"`
	APIKeyEnv      string                `json:"api_key_env,omitempty"` // the variable holding the token
	PlansDirectory string                `json:"plans_directory,omitempty"`
	Env            map[string]string     `json:"env,omitempty"`
	MCPServers     []MCPServer           `json:"mcp_servers,omitempty"` // sorted by Name after Decode
	Hooks          map[string][]HookRule `json:"hooks,omitempty"`       // key = the vendor's event name
	Features       map[string]any        `json:"features,omitempty"`
	Extra          map[string]any        `json:"extra,omitempty"` // vendor-only top-level keys, written back only to Agent
}

// MCPServer is one MCP server entry; Transport is stdio, http or sse.
type MCPServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Variables []MCPVariable     `json:"variables,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
}

// MCPVariable declares a placeholder referenced as ${Name} in an MCP server definition.
type MCPVariable struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// HookRule is one command hook; Timeout is in the vendor's own unit (seconds, or milliseconds for gemini).
type HookRule struct {
	Matcher string `json:"matcher,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}
