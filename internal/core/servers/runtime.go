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

// ServerRuntime is one running listener; Start guards pid reuse and no password, token or nonce is a field.
type ServerRuntime struct {
	Schema     int          `json:"schema"`
	ID         ServerID     `json:"id"`
	Kind       ProcKind     `json:"kind"`
	PID        int          `json:"pid"`
	Start      string       `json:"start"`
	Endpoints  []Endpoint   `json:"endpoints"`
	Started    time.Time    `json:"started"`
	Build      string       `json:"build,omitempty"`
	Exe        string       `json:"exe,omitempty"`
	Status     ServerStatus `json:"status"`
	Host       string       `json:"host,omitempty"`
	Team       string       `json:"team,omitempty"`
	ScopeID    string       `json:"scope_id,omitempty"`
	EgressHost string       `json:"egress_host,omitempty"`
	Seats      int          `json:"seats,omitempty"`
	SpecKey    string       `json:"spec_key,omitempty"`
	Holder     *Holder      `json:"holder,omitempty"`
	Agent      string       `json:"agent,omitempty"`
	Runner     string       `json:"runner,omitempty"`
	Lease      *Lease       `json:"lease,omitempty"`
}

// Holder identifies the process that holds a server or a lease; Start guards pid reuse.
type Holder struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// Endpoint is one way to reach one server; Addr is empty for stdio.
type Endpoint struct {
	Link LinkKind `json:"link"`
	Addr string   `json:"addr"`
}
