package servers

import (
	"strings"
	"time"
)

// MachineID is "mach-" plus 16 lower-case hex digits: the first 8 bytes of SHA-256 of the machine's public key.
type MachineID string

// machinePrefix starts every machine id.
const machinePrefix = "mach-"

// IsValid reports the prefix followed by 16 lower-case hex digits.
func (id MachineID) IsValid() bool {
	if len(id) != len(machinePrefix)+16 || !strings.HasPrefix(string(id), machinePrefix) {
		return false
	}
	return strings.Trim(string(id[len(machinePrefix):]), "0123456789abcdef") == ""
}

// ServerID is "<kind>" for a singleton, else "<kind>:<instance>".
type ServerID string

// Kind returns the kind part.
func (id ServerID) Kind() ServerKind {
	kind, _, _ := strings.Cut(string(id), ":")
	return ServerKind(kind)
}

// Instance returns the instance part; "" for a singleton.
func (id ServerID) Instance() string {
	_, instance, _ := strings.Cut(string(id), ":")
	return instance
}

// IsValid reports a known kind and, when a colon is present, a non-empty instance.
func (id ServerID) IsValid() bool {
	_, instance, colon := strings.Cut(string(id), ":")
	return id.Kind().IsValid() && (!colon || instance != "")
}

// Machine is this machine's identity; one file, written once.
type Machine struct {
	Schema    int       `json:"schema"`
	ID        MachineID `json:"id"`
	PublicKey string    `json:"public_key"` // Ed25519 public key, base64url
	Name      string    `json:"name"`       // display name; the host name at creation; editable
	Created   time.Time `json:"created"`
	ConfigID  string    `json:"config_id"` // config directory identity at creation; a change means a copy
}

// ServerRuntime is one running listener; a password, token or nonce is never a field.
type ServerRuntime struct {
	Schema     int          `json:"schema"`
	ID         ServerID     `json:"id"`
	Kind       ServerKind   `json:"kind"`
	Machine    MachineID    `json:"machine"`
	PID        int          `json:"pid"`
	Start      string       `json:"start"` // process start token; guards pid reuse
	Endpoints  []Endpoint   `json:"endpoints"`
	Started    time.Time    `json:"started"`
	Build      string       `json:"build,omitempty"`
	Exe        string       `json:"exe,omitempty"` // SHA-256 of the executable
	Status     ServerStatus `json:"status"`
	Host       string       `json:"host,omitempty"`        // scoped proxy: daemon, phase, detached or ask
	Team       string       `json:"team,omitempty"`        // scoped proxy only
	ScopeID    string       `json:"scope_id,omitempty"`    // scoped proxy only
	Level      string       `json:"level,omitempty"`       // pair listener only: its admission level
	Protocol   int          `json:"protocol,omitempty"`    // pair listener only
	MinClient  int          `json:"min_client,omitempty"`  // pair listener only
	Features   []string     `json:"features,omitempty"`    // pair listener only
	EgressHost string       `json:"egress_host,omitempty"` // egress tunnel only
	Seats      int          `json:"seats,omitempty"`       // opencode slot: sessions in use
	SpecKey    string       `json:"spec_key,omitempty"`    // opencode slot: digest of the config it serves
}

// Holder identifies the process that holds a server or a lease.
type Holder struct {
	PID   int    `json:"pid"`
	Start string `json:"start"` // process start token; guards pid reuse
}
