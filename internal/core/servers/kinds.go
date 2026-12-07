// Package servers describes every listener the harness runs or leases (standard library only).
package servers

// ServerKind names one kind of listener.
type ServerKind string

// Server kinds.
const (
	KindProxy         ServerKind = "proxy"          // the shared model proxy daemon
	KindProxyScope    ServerKind = "proxy-scope"    // a scoped proxy: phase, ask or standing
	KindMask          ServerKind = "mask"           // the output-masking socket
	KindLive          ServerKind = "live"           // a held agent session's socket
	KindOpencode      ServerKind = "opencode"       // one opencode serve process: warm slot or cold per-run server
	KindMCP           ServerKind = "mcp"            // a stdio MCP server the harness serves
	KindEgress        ServerKind = "egress"         // an ssh SOCKS5 tunnel through another machine
	KindOAuthCallback ServerKind = "oauth-callback" // a login's loopback callback
	KindClip          ServerKind = "clip"           // the macOS clipboard bridge socket
)

// IsValid reports one of the nine values.
func (k ServerKind) IsValid() bool {
	switch k {
	case KindProxy, KindProxyScope, KindMask, KindLive, KindOpencode,
		KindMCP, KindEgress, KindOAuthCallback, KindClip:
		return true
	}
	return false
}

// ID returns the id of this kind's singleton.
func (k ServerKind) ID() ServerID { return ServerID(k) }

// Instance returns the id of one instance: "<kind>:<instance>".
func (k ServerKind) Instance(instance string) ServerID {
	return ServerID(string(k) + ":" + instance)
}

// LinkKind says how a client reaches a listener.
type LinkKind string

// Link kinds. Another machine is reached by ssh over the tailnet; tailnet listeners arrive with pairing.
const (
	LinkLoopback LinkKind = "loopback" // TCP on 127.0.0.1 or ::1
	LinkUnix     LinkKind = "unix"     // a socket file
	LinkStdio    LinkKind = "stdio"    // the pipes of a spawned child
	LinkSSH      LinkKind = "ssh"      // a command's stdio carried by ssh to a tailnet machine
)

// IsValid reports one of the four values.
func (k LinkKind) IsValid() bool {
	return k == LinkLoopback || k == LinkUnix || k == LinkStdio || k == LinkSSH
}

// Proto is the protocol spoken on a link.
type Proto string

// Protocols.
const (
	ProtoHTTP     Proto = "http"     // request and response JSON
	ProtoHTTPSSE  Proto = "http+sse" // the same plus an event stream
	ProtoNDJSON   Proto = "ndjson"   // one request line, then event lines
	ProtoMCP      Proto = "mcp"      // JSON-RPC 2.0 as MCP
	ProtoSOCKS5   Proto = "socks5"
	ProtoOpencode Proto = "opencode" // opencode's REST plus its event stream
)

// IsValid reports one of the six values.
func (p Proto) IsValid() bool {
	switch p {
	case ProtoHTTP, ProtoHTTPSSE, ProtoNDJSON, ProtoMCP, ProtoSOCKS5, ProtoOpencode:
		return true
	}
	return false
}

// AuthMethod is one way a listener admits a caller; admission is credential checking, not a restriction.
type AuthMethod string

// Auth methods.
const (
	AuthLoopbackHost  AuthMethod = "loopback_host"  // the Host header names loopback
	AuthRouterSecret  AuthMethod = "router_secret"  // the machine-wide secret
	AuthSessionToken  AuthMethod = "session_token"  // a per-run cct_ token
	AuthClientToken   AuthMethod = "client_token"   // an editor's cck_ token
	AuthPeerUID       AuthMethod = "peer_uid"       // the unix peer has this uid
	AuthFileMode      AuthMethod = "file_mode"      // a 0600 socket in a 0700 directory
	AuthBasicPassword AuthMethod = "basic_password" // a per-server random password
	AuthParent        AuthMethod = "parent"         // whoever spawned the child
	AuthSSHD          AuthMethod = "sshd"           // the far sshd, or Tailscale SSH, authenticated the user
	AuthNone          AuthMethod = "none"
)

// IsValid reports one of the ten values.
func (m AuthMethod) IsValid() bool {
	switch m {
	case AuthLoopbackHost, AuthRouterSecret, AuthSessionToken, AuthClientToken, AuthPeerUID, AuthFileMode,
		AuthBasicPassword, AuthParent, AuthSSHD, AuthNone:
		return true
	}
	return false
}

// Lifetime says how long a listener lives and who ends it.
type Lifetime string

// Lifetimes.
const (
	LifeDaemon   Lifetime = "daemon"    // outlives its starter; restarted on demand
	LifeProcess  Lifetime = "process"   // lives and dies with one process that also does other work
	LifeLeased   Lifetime = "leased"    // kept warm and handed out per use
	LifeOneshot  Lifetime = "oneshot"   // serves one exchange and closes
	LifeOnDemand Lifetime = "on_demand" // started by the OS when a client connects
)

// IsValid reports one of the five values.
func (l Lifetime) IsValid() bool {
	switch l {
	case LifeDaemon, LifeProcess, LifeLeased, LifeOneshot, LifeOnDemand:
		return true
	}
	return false
}

// ServerStatus is where a listener stands.
type ServerStatus string

// Server statuses.
const (
	ServerDown     ServerStatus = "down"
	ServerSpawning ServerStatus = "spawning"
	ServerUp       ServerStatus = "up"
	ServerRetiring ServerStatus = "retiring" // draining; takes no new work
)

// IsValid reports one of the four values.
func (s ServerStatus) IsValid() bool {
	return s == ServerDown || s == ServerSpawning || s == ServerUp || s == ServerRetiring
}

// LeaseStatus is where one leased session stands.
type LeaseStatus string

// Lease statuses.
const (
	LeaseLeased   LeaseStatus = "leased"   // session created, environment set, proof passed
	LeaseReleased LeaseStatus = "released" // the run ended; the session is kept
	LeaseDropped  LeaseStatus = "dropped"  // the session was deleted
	LeaseOrphaned LeaseStatus = "orphaned" // the holder process exited; the follower ended it
)

// IsValid reports one of the four values.
func (s LeaseStatus) IsValid() bool {
	return s == LeaseLeased || s == LeaseReleased || s == LeaseDropped || s == LeaseOrphaned
}

// LeasePath says which server a lease sits on: a warm pooled one or a cold per-run one.
type LeasePath string

// Lease paths.
const (
	PathLeased LeasePath = "leased" // a seat on a warm pooled server
	PathCold   LeasePath = "cold"   // a per-run server started for this lease
)

// IsValid reports one of the two values.
func (p LeasePath) IsValid() bool { return p == PathLeased || p == PathCold }

// TargetKind says where a command or dispatch runs.
type TargetKind string

// Target kinds.
const (
	TargetLocal TargetKind = "local"
	TargetSSH   TargetKind = "ssh" // on a tailnet machine, over ssh
)

// IsValid reports one of the two values.
func (k TargetKind) IsValid() bool { return k == TargetLocal || k == TargetSSH }

// EgressPath says how an outbound request leaves this machine.
type EgressPath string

// Egress paths.
const (
	EgressDirect      EgressPath = "direct"
	EgressEnvProxy    EgressPath = "env_proxy"    // the environment's HTTP(S)_PROXY
	EgressSSHSocks    EgressPath = "ssh_socks"    // a SOCKS5 tunnel through another machine, for one process
	EgressTailnetExit EgressPath = "tailnet_exit" // that machine is the active exit node, so direct leaves through it
)

// IsValid reports one of the four values.
func (p EgressPath) IsValid() bool {
	return p == EgressDirect || p == EgressEnvProxy || p == EgressSSHSocks || p == EgressTailnetExit
}
