// Package proto defines schema-1 pairing and read-only session messages.
package proto

import (
	"encoding/hex"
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

// Status is GET /v1/status. Sessions are supplied by the embedding application.
type Status struct {
	Schema    int                `json:"schema"`
	StartedAt time.Time          `json:"started_at"`
	Device    DeviceRegistration `json:"device"`
	Sessions  []SessionStatus    `json:"sessions"`
}

type EventType string

const (
	Snapshot EventType = "snapshot"
	Update   EventType = "status"
	Done     EventType = "done"
)

// SessionEvent is one SSE data payload. Reconnection starts with a fresh snapshot, not historical replay.
type SessionEvent struct {
	Schema   int             `json:"schema"`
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
