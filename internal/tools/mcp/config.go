// Package mcp provides reusable MCP client connections, tool discovery, and server health probes.
package mcp

import "github.com/edotau/claude-code/internal/core/capability"

// DefaultTimeout bounds MCP session initialization and tool discovery when ServerConfig.Timeout is unset.
const DefaultTimeout = capability.DefaultMCPTimeout

// ServerConfig aliases capability.MCPServer so tools and vendorcfg share one MCP server shape.
type ServerConfig = capability.MCPServer

// FromCapability builds a ServerConfig from a capability declaration without aliasing slices or maps.
func FromCapability(cap capability.Capability) ServerConfig {
	return cap.MCPServer()
}
