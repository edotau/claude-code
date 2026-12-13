// Package assets holds the embedded built-in defaults: providers, capabilities, routing and prices.
//
// Every document is JSON with a top-level "schema" key. Accessors return copies, so a caller can never change
// the bytes another caller reads.
package assets

import (
	"embed"
	"encoding/json"
	"io/fs"
)

//go:embed providers/defaults.json
var providerDefaults []byte

//go:embed models/defaults.json
var modelDefaults []byte

//go:embed capabilities/defaults.json
var capabilityDefaults []byte

//go:embed routing/defaults.json
var routingDefaults []byte

//go:embed prices/defaults.json
var priceDefaults []byte

//go:embed decisions/defaults.json
var decisionDefaults []byte

//go:embed settings/template.json
var settingsTemplate []byte

//go:embed settings/user.json
var userSettings []byte

//go:embed settings/order.json
var settingsOrder []byte

//go:embed settings/deny.json
var denyList []byte

//go:embed opencode/harness.js
var opencodePlugin []byte

//go:embed science/science.toml
var scienceConfig []byte

// files holds the same documents as a tree for callers that walk by path.
//
//go:embed providers models capabilities routing prices decisions
var files embed.FS

// ProviderDefaults returns a copy of the built-in provider registry (providers/defaults.json).
func ProviderDefaults() []byte { return clone(providerDefaults) }

// ModelDefaults returns a copy of the built-in model catalog (models/defaults.json).
func ModelDefaults() []byte { return clone(modelDefaults) }

// CapabilityDefaults returns a copy of the built-in capability set (capabilities/defaults.json).
func CapabilityDefaults() []byte { return clone(capabilityDefaults) }

// RoutingDefaults returns a copy of the built-in routing table and model catalog (routing/defaults.json).
func RoutingDefaults() []byte { return clone(routingDefaults) }

// PriceDefaults returns a copy of the built-in effective-dated price rows (prices/defaults.json).
func PriceDefaults() []byte { return clone(priceDefaults) }

// DecisionDefaults returns a copy of the built-in System One decision contracts (decisions/defaults.json).
func DecisionDefaults() []byte { return clone(decisionDefaults) }

// SettingsTemplate returns a copy of the starter settings.json (settings/template.json); it has no "schema" key.
func SettingsTemplate() []byte { return clone(settingsTemplate) }

// UserSettings returns a copy of the keys every user settings.json carries (settings/user.json): they stay visible and
// editable there, so a launch fills in a missing one and never overwrites one the owner set.
func UserSettings() []byte { return clone(userSettings) }

// SettingsOrder is the top-level keys of settings.json in the order its schema lists them (settings/order.json, the
// "properties" of json.schemastore.org/claude-code-settings.json); a written settings.json follows it.
func SettingsOrder() []string {
	var keys []string
	_ = json.Unmarshal(settingsOrder, &keys) // embedded and checked by the build's tests
	return keys
}

// DenyList is the deny list compiled into the hook binary: rows and named checks no run-time file can change.
func DenyList() []byte { return clone(denyList) }

// OpencodePlugin returns a copy of the opencode plugin that calls the hook binary (opencode/harness.js).
func OpencodePlugin() []byte { return clone(opencodePlugin) }

// ScienceConfig returns a copy of the claude-science settings the science launcher passes (science/science.toml).
func ScienceConfig() []byte { return clone(scienceConfig) }

// FS returns a read-only view of every embedded document, rooted at this package directory.
func FS() fs.FS { return files }

func clone(b []byte) []byte {
	return append([]byte(nil), b...)
}
