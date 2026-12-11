// Package proto defines the schema-1 remote devices wire: pairing, approval, status, events and RPC.
package devices

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/status"
)

const Schema = 1

// DeviceID is minted by the host, never selected by a remote client.
type DeviceID string

func ParseDeviceID(value string) (DeviceID, error) {
	id := DeviceID(value)
	return id, id.Validate()
}

func (id DeviceID) String() string { return string(id) }

func (id DeviceID) Validate() error {
	value := string(id)
	if len(value) != 12 || !strings.HasPrefix(value, "dev-") || strings.ToLower(value) != value {
		return errors.New("device id must be dev- followed by eight lower-case hex digits")
	}
	_, err := hex.DecodeString(value[4:])
	return err
}

// Level is the host's admission policy; the CLI reads it from DEVICES_AUTH or --auth.
type Level string

const (
	Tailnet Level = "tailnet" // same-user tailnet peers need nothing more; paired devices still work
	Cached  Level = "cached"  // every caller presents a paired device token
	Always  Level = "always"  // every connection needs a fresh host approval
)

func ParseLevel(value string) (Level, error) {
	switch level := Level(value); level {
	case Tailnet, Cached, Always:
		return level, nil
	case "":
		return Tailnet, nil
	}
	return "", errors.New("auth level must be tailnet, cached or always")
}

// Scope is chosen when a grant is made and never widened later; view reads, drive also sends and dispatches.
type Scope string

const (
	View  Scope = "view"
	Drive Scope = "drive"
)

// Allows reports whether a grant of s covers a method that needs want; an empty scope reads as view.
func (s Scope) Allows(want Scope) bool { return want != Drive || s == Drive }

func ParseScope(value string) (Scope, error) {
	switch scope := Scope(value); scope {
	case View, Drive:
		return scope, nil
	}
	return "", errors.New("scope must be view or drive")
}

// Capabilities lists what this host serves; clients ignore names they do not know and treat missing ones as absent.
var Capabilities = []string{"status", "events", "events.resume", "rpc.read", "rpc.drive", "approve"}

// PairChallenge is returned only to the local host; Token and PairURI must never be logged or persisted.
type PairChallenge struct {
	Schema    int       `json:"schema"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	PairURI   string    `json:"pair_uri"`
}

// PairAccept is the bootstrap POST /pair body. The caller's identity comes exclusively from WhoIs.
type PairAccept struct {
	Schema int    `json:"schema"`
	Token  string `json:"token"`
	Name   string `json:"name"`
}

func (p PairAccept) Validate() error {
	if p.Schema != Schema {
		return errors.New("unsupported pairing schema")
	}
	if !ValidToken(p.Token, "ccp_", 16) {
		return errors.New("invalid pairing token")
	}
	return ValidateName(p.Name)
}

// DeviceRegistration is the public device view; it deliberately has no token hash.
type DeviceRegistration struct {
	Schema        int       `json:"schema"`
	DeviceID      DeviceID  `json:"device_id"`
	TailscaleNode string    `json:"tailscale_node"`
	TailscaleUser string    `json:"tailscale_user"`
	Name          string    `json:"name"`
	Scope         Scope     `json:"scope,omitempty"`
	PairedAt      time.Time `json:"paired_at"`
	LastSeen      time.Time `json:"last_seen"`
}

// PairResult returns the caller's own device token once, after its hash is durably registered.
type PairResult struct {
	Schema int                `json:"schema"`
	Device DeviceRegistration `json:"device"`
	Token  string             `json:"token"`
}

// SessionStatus carries only display metadata, not prompts, environment values or raw agent output.
type SessionStatus struct {
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Status    status.DispatchStatus `json:"status"`
	UpdatedAt time.Time             `json:"updated_at"`
}

// Status is GET /v1/status. Device is empty for callers admitted without a paired device.
type Status struct {
	Schema       int                `json:"schema"`
	StartedAt    time.Time          `json:"started_at"`
	Level        Level              `json:"level"`
	Scope        Scope              `json:"scope"`
	Capabilities []string           `json:"capabilities"`
	Device       DeviceRegistration `json:"device"`
	Sessions     []SessionStatus    `json:"sessions"`
}

// RPCRequest is POST /v1/rpc; drive methods need an ID so a retry returns the first result.
type RPCRequest struct {
	Schema int             `json:"schema"`
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type RPCResponse struct {
	Schema int             `json:"schema"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// ApprovalRequest is the bootstrap POST /approve body at the always level.
type ApprovalRequest struct {
	Schema int    `json:"schema"`
	Name   string `json:"name"`
}

// ApprovalTicket returns a connection token once; it admits nothing until the host runs remote devices --approve.
type ApprovalTicket struct {
	Schema    int       `json:"schema"`
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type EventType string

const (
	Snapshot EventType = "snapshot"
	Update   EventType = "status"
	Done     EventType = "done"
	Reset    EventType = "reset" // the resume point fell out of the buffer; a fresh snapshot follows
)

// SessionEvent is one SSE data payload; Seq is the SSE id that Last-Event-ID resumes after.
type SessionEvent struct {
	Schema   int             `json:"schema"`
	Seq      uint64          `json:"seq"`
	Type     EventType       `json:"type"`
	At       time.Time       `json:"at"`
	Session  *SessionStatus  `json:"session,omitempty"`
	Sessions []SessionStatus `json:"sessions,omitempty"`
}

type Error struct {
	Schema  int    `json:"schema"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidToken keeps pairing and device credentials in disjoint, fixed-length namespaces.
func ValidToken(token, prefix string, size int) bool {
	if len(token) != len(prefix)+size*2 || !strings.HasPrefix(token, prefix) {
		return false
	}
	value := token[len(prefix):]
	_, err := hex.DecodeString(value)
	return err == nil && value == strings.ToLower(value)
}

func ValidateName(name string) error {
	if !utf8.ValidString(name) || strings.TrimSpace(name) != name || name == "" || utf8.RuneCountInString(name) > 80 {
		return errors.New("device name must contain 1 to 80 characters without surrounding whitespace")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return errors.New("device name must not contain control characters")
		}
	}
	return nil
}
