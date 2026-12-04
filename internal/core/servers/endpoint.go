package servers

import "time"

// AdvertSource says how the holder of an address learned it.
type AdvertSource string

// Advert sources.
const (
	SourceRuntimeFile AdvertSource = "runtime_file" // read from a record on the same machine
	SourceTailnet     AdvertSource = "tailnet"      // the MagicDNS name and addresses from tailscale status
	SourceOffer       AdvertSource = "offer"        // carried in a pairing link
	SourceSSHConfig   AdvertSource = "ssh_config"   // an ssh alias
	SourceManual      AdvertSource = "manual"       // typed by a person
)

// IsValid reports one of the five values.
func (s AdvertSource) IsValid() bool {
	switch s {
	case SourceRuntimeFile, SourceTailnet, SourceOffer, SourceSSHConfig, SourceManual:
		return true
	}
	return false
}

// Endpoint is one way to reach one server.
type Endpoint struct {
	Link    LinkKind     `json:"link"`
	Addr    string       `json:"addr"`              // host:port, a socket path or an ssh destination; empty for stdio
	TLS     bool         `json:"tls,omitempty"`     // the listener speaks HTTPS on this address
	Source  AdvertSource `json:"source"`            // how this value was learned
	Checked time.Time    `json:"checked,omitempty"` // last successful use
}

// TargetKind says where a command or dispatch runs.
type TargetKind string

// Target kinds.
const (
	TargetLocal TargetKind = "local"
	TargetSSH   TargetKind = "ssh"
	TargetRPC   TargetKind = "rpc"
)

// IsValid reports one of the three values.
func (k TargetKind) IsValid() bool { return k == TargetLocal || k == TargetSSH || k == TargetRPC }

// EgressPath says how an outbound request leaves this machine.
type EgressPath string

// Egress paths.
const (
	EgressDirect      EgressPath = "direct"
	EgressEnvProxy    EgressPath = "env_proxy"    // the environment's HTTP(S)_PROXY
	EgressSSHSocks    EgressPath = "ssh_socks"    // a host's SOCKS5 tunnel
	EgressTailnetExit EgressPath = "tailnet_exit" // the host is the active exit node, so direct leaves through it
)

// IsValid reports one of the four values.
func (p EgressPath) IsValid() bool {
	return p == EgressDirect || p == EgressEnvProxy || p == EgressSSHSocks || p == EgressTailnetExit
}

// AddrClass classifies a destination address before a dial.
type AddrClass string

// Address classes.
const (
	AddrPublic        AddrClass = "public"
	AddrLiteralLocal  AddrClass = "literal_local"  // an IP literal or localhost written in config
	AddrProxyHost     AddrClass = "proxy_host"     // a host named by the proxy environment
	AddrCGNAT         AddrClass = "cgnat"          // 100.64.0.0/10
	AddrResolvedLocal AddrClass = "resolved_local" // a name that resolved into a non-public range
)

// IsValid reports one of the five values.
func (c AddrClass) IsValid() bool {
	switch c {
	case AddrPublic, AddrLiteralLocal, AddrProxyHost, AddrCGNAT, AddrResolvedLocal:
		return true
	}
	return false
}
