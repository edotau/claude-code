// Package audit appends metadata about sensitive operations, never the credentials those operations use.
package audit

import (
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/core/ids"
)

// Action is the closed vocabulary of audit operations.
type Action string

// Audit actions describe events that already happened; recording one never authorizes or refuses an operation.
const (
	ActionVaultSet          Action = "vault_set"
	ActionVaultRM           Action = "vault_rm"
	ActionVaultRotate       Action = "vault_rotate"
	ActionProviderSwitch    Action = "provider_switch"
	ActionModelPin          Action = "model_pin"
	ActionRouterFallback    Action = "router_fallback"
	ActionSpendCapHit       Action = "spend_cap_hit"
	ActionResolveOutOfScope Action = "resolve_out_of_scope"
	ActionLaneLand          Action = "lane_land"
	ActionLaneEject         Action = "lane_eject"
	ActionConfigWrite       Action = "config_write"
)

// Valid reports whether a is a registered audit action.
func (a Action) Valid() bool {
	switch a {
	case ActionVaultSet, ActionVaultRM, ActionVaultRotate, ActionProviderSwitch, ActionModelPin,
		ActionRouterFallback, ActionSpendCapHit, ActionResolveOutOfScope, ActionLaneLand,
		ActionLaneEject, ActionConfigWrite:
		return true
	default:
		return false
	}
}

// Entry accepts sanitized identifiers and metadata, never credentials, bodies, command output or raw errors.
type Entry struct {
	Schema    int               `json:"schema"`
	Timestamp time.Time         `json:"at"`
	Action    Action            `json:"action"`
	Actor     string            `json:"actor"`
	Subject   string            `json:"subject"` // A secret's name, never its value.
	Detail    map[string]string `json:"detail,omitempty"`
	Trace     ids.DispatchID    `json:"trace,omitempty"`
}

func validateEntry(e Entry) error {
	if !e.Action.Valid() {
		return errors.New("audit: invalid action")
	}
	if hasCredential(e.Actor) || hasCredential(e.Subject) || hasCredential(string(e.Trace)) {
		return errors.New("audit: credentials are not audit metadata")
	}
	for key, value := range e.Detail {
		if credentialField(key) || hasCredential(key) || hasCredential(value) {
			return errors.New("audit: credential-bearing detail is not allowed")
		}
	}
	return nil
}

// Reject value-bearing fields, while permitting references such as secret_name, key_id and token_count.
func credentialField(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.NewReplacer("-", "", ".", "", "_", "", " ", "").Replace(key)
	switch key {
	case "secret", "value", "raw", "body", "payload", "password", "passwd", "credential", "credentials",
		"token", "key", "apikey", "accesstoken", "refreshtoken", "idtoken", "clientsecret",
		"authorization", "cookie", "setcookie", "privatekey", "secretvalue", "secretkey":
		return true
	default:
		return false
	}
}

// This catches recognizable credential forms, not arbitrary secrets; the metadata-only caller contract still applies.
func hasCredential(value string) bool {
	lower := strings.ToLower(value)
	if strings.Contains(lower, "-----begin ") {
		return true
	}
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("=:,;\"'{}[]()", r)
	})
	return slices.ContainsFunc(words, credentialWord)
}

func credentialWord(word string) bool {
	if word == "bearer" || word == "basic" {
		return true
	}
	for _, marker := range []string{"sk-", "cct_", "cck_", "ccp_", "ccd_", "ghp_", "gho_", "ghu_", "ghs_",
		"github_pat_", "xoxb-", "xoxp-", "dapi", "eyj"} {
		if strings.HasPrefix(word, marker) && len(word) > len(marker) {
			return true
		}
	}
	return false
}
