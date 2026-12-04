// Package capability describes agent tools without launching commands or resolving their environment.
package capability

import "github.com/edotau/claude-code/internal/core/route"

// Kind names how a capability is delivered, independently of its effects.
type Kind string

// Capability kinds.
const (
	KindCLI       Kind = "cli"
	KindMCP       Kind = "mcp"
	KindBuiltin   Kind = "builtin"
	KindExtension Kind = "extension"
	KindSkill     Kind = "skill"
)

// Valid reports a known capability kind.
func (k Kind) Valid() bool {
	switch k {
	case KindCLI, KindMCP, KindBuiltin, KindExtension, KindSkill:
		return true
	}
	return false
}

// defaultRunner applies catalog defaults only when the capability does not name its runners explicitly.
func (k Kind) defaultRunner(r route.Runner) bool {
	if !r.Valid() || r == route.RunnerHTTP {
		return false
	}
	switch k {
	case KindCLI, KindBuiltin:
		return true
	case KindMCP, KindSkill:
		return r == route.RunnerCLI || r == route.RunnerServe || r == route.RunnerSDK
	case KindExtension:
		return r == route.RunnerCLI || r == route.RunnerServe
	}
	return false
}

// Access describes the strongest declared effect, not an authorization decision.
type Access string

// Capability and tool effects.
const (
	AccessRead    Access = "read"
	AccessWrite   Access = "write"
	AccessNetwork Access = "network"
	AccessExec    Access = "exec"
)

// Valid reports a known effect.
func (a Access) Valid() bool {
	return a == AccessRead || a == AccessWrite || a == AccessNetwork || a == AccessExec
}

// Transport is the MCP transport; CLI and builtin capabilities may leave it empty.
type Transport string

// MCP transports.
const (
	TransportStdio Transport = "stdio"
	TransportHTTP  Transport = "http"
	TransportSSE   Transport = "sse"
)

// Valid reports a known MCP transport.
func (t Transport) Valid() bool {
	return t == TransportStdio || t == TransportHTTP || t == TransportSSE
}
