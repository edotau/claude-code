package assets_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
)

func TestEmbeddedDocumentsAreValidJSON(t *testing.T) {
	versioned := []struct {
		name string
		data []byte
	}{
		{"providers", assets.ProviderDefaults()},
		{"models", assets.ModelDefaults()},
		{"capabilities", assets.CapabilityDefaults()},
		{"routing", assets.RoutingDefaults()},
		{"prices", assets.PriceDefaults()},
		{"decisions", assets.DecisionDefaults()},
	}
	for _, doc := range versioned {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(doc.data, &obj); err != nil {
			t.Fatalf("%s is not a JSON object: %v", doc.name, err)
		}
		var schema int
		if err := json.Unmarshal(obj["schema"], &schema); err != nil || schema < 1 {
			t.Fatalf("%s has invalid schema %q: %v", doc.name, obj["schema"], err)
		}
	}

	var tmpl map[string]json.RawMessage
	if err := json.Unmarshal(assets.SettingsTemplate(), &tmpl); err != nil {
		t.Fatalf("SettingsTemplate is not a JSON object: %v", err)
	}
	if _, hasSchema := tmpl["schema"]; hasSchema {
		t.Fatal("SettingsTemplate unexpectedly carries a schema key")
	}
}

func TestAccessorsReturnIndependentCopies(t *testing.T) {
	accessors := []struct {
		name string
		fn   func() []byte
	}{
		{"providers", assets.ProviderDefaults},
		{"models", assets.ModelDefaults},
		{"capabilities", assets.CapabilityDefaults},
		{"routing", assets.RoutingDefaults},
		{"prices", assets.PriceDefaults},
		{"decisions", assets.DecisionDefaults},
		{"settings", assets.SettingsTemplate},
	}
	for _, tc := range accessors {
		first := tc.fn()
		if len(first) == 0 {
			t.Fatalf("%s returned empty slice", tc.name)
		}
		orig := first[0]
		first[0] ^= 0xff
		if second := tc.fn(); second[0] != orig {
			t.Fatalf("%s mutation leaked across calls", tc.name)
		}
	}
}

func TestFSMatchesByteAccessors(t *testing.T) {
	files := []struct {
		path string
		want []byte
	}{
		{"providers/defaults.json", assets.ProviderDefaults()},
		{"models/defaults.json", assets.ModelDefaults()},
		{"capabilities/defaults.json", assets.CapabilityDefaults()},
		{"routing/defaults.json", assets.RoutingDefaults()},
		{"prices/defaults.json", assets.PriceDefaults()},
		{"decisions/defaults.json", assets.DecisionDefaults()},
	}
	for _, tc := range files {
		got, err := fs.ReadFile(assets.FS(), tc.path)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", tc.path, err)
		}
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("FS(%q) bytes differ from accessor", tc.path)
		}
	}
}
