package servers

import (
	"strings"
	"time"
)

// ServerID is "<kind>" for a singleton, else "<kind>:<instance>".
type ServerID string

// Kind returns the kind part.
func (id ServerID) Kind() ProcKind {
	kind, _, _ := strings.Cut(string(id), ":")
	return ProcKind(kind)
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

// ServerIDEnv carries a pooled process's ServerID into the process it spawns.
const ServerIDEnv = "CLAUDE_CODE_SERVER_ID"

// ServerRuntime is one running listener; a password, token or nonce is never a field.
type ServerRuntime struct {
	Schema     int          `json:"schema"`
	ID         ServerID     `json:"id"`
	Kind       ProcKind     `json:"kind"`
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
	EgressHost string       `json:"egress_host,omitempty"` // egress tunnel only: the machine it leaves through
	Seats      int          `json:"seats,omitempty"`       // opencode slot: sessions in use
	SpecKey    string       `json:"spec_key,omitempty"`    // opencode slot: digest of the config it serves
	Holder     *Holder      `json:"holder,omitempty"`      // coworker: the process that spawned and owns it
	Agent      string       `json:"agent,omitempty"`       // coworker: the agent it runs, as route names it
	Runner     string       `json:"runner,omitempty"`      // coworker: the runner it runs through, as route names it
	Lease      *Lease       `json:"lease,omitempty"`       // coworker: the lease it serves now
}

// Holder identifies the process that holds a server or a lease.
type Holder struct {
	PID   int    `json:"pid"`
	Start string `json:"start"` // process start token; guards pid reuse
}

// Endpoint is one way to reach one server.
type Endpoint struct {
	Link LinkKind `json:"link"`
	Addr string   `json:"addr"` // host:port, a socket path or an ssh destination; empty for stdio
}
