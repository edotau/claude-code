// Package servers describes every listener the harness runs or leases (standard library only).
package servers

// ProcKind names one kind of listener.
type ProcKind string

// Server kinds.
const (
	ProcProxy         ProcKind = "proxy"          // the shared model proxy daemon
	ProcProxyScope    ProcKind = "proxy-scope"    // a scoped proxy: phase, ask or standing
	ProcMask          ProcKind = "mask"           // the output-masking socket
	ProcLive          ProcKind = "live"           // a held agent session's socket
	ProcCoworker      ProcKind = "coworker"       // one pooled worker process: an opencode serve slot or a pi rpc worker
	ProcMCP           ProcKind = "mcp"            // a stdio MCP server the harness serves
	ProcEgress        ProcKind = "egress"         // an ssh SOCKS5 tunnel through another machine
	ProcOAuthCallback ProcKind = "oauth-callback" // a login's loopback callback
	ProcClip          ProcKind = "clip"           // the macOS clipboard bridge socket
)

// IsValid reports one of the nine values.
func (k ProcKind) IsValid() bool {
	switch k {
	case ProcProxy, ProcProxyScope, ProcMask, ProcLive, ProcCoworker,
		ProcMCP, ProcEgress, ProcOAuthCallback, ProcClip:
		return true
	}
	return false
}

// ID returns the id of this kind's singleton.
func (k ProcKind) ID() ServerID { return ServerID(k) }

// Instance returns the id of one instance: "<kind>:<instance>".
func (k ProcKind) Instance(instance string) ServerID {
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
