// Package servers describes every listener the harness runs or leases (standard library only).
package servers

// ProcKind names one kind of process the harness runs or leases.
type ProcKind string

// ProcProxy is the shared model proxy daemon.
const ProcProxy ProcKind = "proxy"

// ProcProxyScope is a scoped proxy: phase, ask or standing.
const ProcProxyScope ProcKind = "proxy-scope"

// ProcMask is the output-masking socket.
const ProcMask ProcKind = "mask"

// ProcLive is a held agent session's socket.
const ProcLive ProcKind = "live"

// ProcCoworker is one pooled worker process: an opencode serve slot or a pi rpc worker.
const ProcCoworker ProcKind = "coworker"

// ProcMCP is a stdio MCP server the harness serves.
const ProcMCP ProcKind = "mcp"

// ProcEgress is an ssh SOCKS5 tunnel through another machine.
const ProcEgress ProcKind = "egress"

// ProcOAuthCallback is a login's loopback callback.
const ProcOAuthCallback ProcKind = "oauth-callback"

// ProcClip is the macOS clipboard bridge socket.
const ProcClip ProcKind = "clip"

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

// LinkLoopback is TCP on 127.0.0.1 or ::1.
const LinkLoopback LinkKind = "loopback"

// LinkUnix is a socket file.
const LinkUnix LinkKind = "unix"

// LinkStdio is the pipes of a spawned child.
const LinkStdio LinkKind = "stdio"

// LinkSSH is a command's stdio carried by ssh to a tailnet machine.
const LinkSSH LinkKind = "ssh"

// IsValid reports one of the four values.
func (k LinkKind) IsValid() bool {
	return k == LinkLoopback || k == LinkUnix || k == LinkStdio || k == LinkSSH
}

// ServerStatus is where a listener stands.
type ServerStatus string

// ServerDown is a listener that is not running.
const ServerDown ServerStatus = "down"

// ServerSpawning is a listener that is starting.
const ServerSpawning ServerStatus = "spawning"

// ServerUp is a listener that is serving.
const ServerUp ServerStatus = "up"

// ServerRetiring is a draining listener that takes no new work.
const ServerRetiring ServerStatus = "retiring"

// IsValid reports one of the four values.
func (s ServerStatus) IsValid() bool {
	return s == ServerDown || s == ServerSpawning || s == ServerUp || s == ServerRetiring
}

// LeaseStatus is where one leased session stands.
type LeaseStatus string

// LeaseLeased is a lease whose session is created, environment set and proof passed.
const LeaseLeased LeaseStatus = "leased"

// LeaseReleased is a lease whose run ended and whose session is kept.
const LeaseReleased LeaseStatus = "released"

// LeaseDropped is a lease whose session was deleted.
const LeaseDropped LeaseStatus = "dropped"

// LeaseOrphaned is a lease whose holder process exited and the follower ended it.
const LeaseOrphaned LeaseStatus = "orphaned"

// IsValid reports one of the four values.
func (s LeaseStatus) IsValid() bool {
	return s == LeaseLeased || s == LeaseReleased || s == LeaseDropped || s == LeaseOrphaned
}

// LeasePath says which server a lease sits on: a warm pooled one or a cold per-run one.
type LeasePath string

// PathLeased is a seat on a warm pooled server.
const PathLeased LeasePath = "leased"

// PathCold is a per-run server started for this lease.
const PathCold LeasePath = "cold"

// IsValid reports one of the two values.
func (p LeasePath) IsValid() bool { return p == PathLeased || p == PathCold }

// EgressPath says how an outbound request leaves this machine.
type EgressPath string

// EgressDirect leaves the machine without a proxy.
const EgressDirect EgressPath = "direct"

// EgressEnvProxy is the environment's HTTP(S)_PROXY.
const EgressEnvProxy EgressPath = "env_proxy"

// EgressSSHSocks is a SOCKS5 tunnel through another machine, for one process.
const EgressSSHSocks EgressPath = "ssh_socks"

// EgressTailnetExit is the active exit node, so direct leaves through that machine.
const EgressTailnetExit EgressPath = "tailnet_exit"

// IsValid reports one of the four values.
func (p EgressPath) IsValid() bool {
	return p == EgressDirect || p == EgressEnvProxy || p == EgressSSHSocks || p == EgressTailnetExit
}
