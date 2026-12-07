package toolset

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
)

// TestLoadMergesOverlayAndClonesDefaults checks defaults loading, defensive cloning, and overlay operations.
func TestLoadMergesOverlayAndClonesDefaults(t *testing.T) {
	if set, err := Load(DefaultCapabilities(), nil); err != nil || set.Schema != Schema || len(set.Items) == 0 {
		t.Fatalf("Load(DefaultCapabilities, nil) = (%+v, %v)", set, err)
	}
	defaults := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:b", Kind: capability.KindMCP, Args: []string{"orig"}, Transport: capability.TransportStdio, Access: capability.AccessNetwork},
		{ID: "cli:drop", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	overlay := []byte(`{
		"schema": 1,
		"capabilities": {
			"cli:a": {"kind": "cli", "command": "tool-a", "access": "read"},
			"mcp:b": {"enabled": true},
			"cli:drop": null
		},
		"items": [
			{"id": "cli:added", "kind": "cli", "access": "exec"}
		]
	}`)
	set, err := Load(defaults, overlay)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defaults[1].Args[0] = "mutated"

	gotIDs := make([]string, len(set.Items))
	for i, item := range set.Items {
		gotIDs[i] = item.ID
	}
	if !slices.Equal(gotIDs, []string{"cli:a", "mcp:b", "cli:added"}) {
		t.Fatalf("item order = %v, want [cli:a mcp:b cli:added]", gotIDs)
	}
	if row, _ := set.ByID("cli:a"); row.Command != "tool-a" || !row.Enabled {
		t.Fatalf("replaced cli:a = %+v", row)
	}
	if row, _ := set.ByID("mcp:b"); !row.Enabled || !slices.Equal(row.Args, []string{"orig"}) {
		t.Fatalf("toggled mcp:b = %+v", row)
	}
}

// TestLoadRejectsInvalidInputs verifies strict schema, field, duplicate, and enum validation.
func TestLoadRejectsInvalidInputs(t *testing.T) {
	base := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	badOverlays := []struct {
		name string
		json string
	}{
		{"wrong schema", `{"schema": 9}`},
		{"unknown top field", `{"unknown": true}`},
		{"trailing data", `{}{}`},
		{"toggle missing id", `{"capabilities": {"cli:missing": {"enabled": true}}}`},
		{"partial row without kind", `{"capabilities": {"cli:a": {"enabled": true, "summary": "x"}}}`},
		{"duplicate id across forms", `{"capabilities": {"cli:a": null}, "items": [{"id": "cli:a", "enabled": false}]}`},
		{"mismatched key and id", `{"capabilities": {"cli:a": {"id": "cli:b", "kind": "cli", "access": "read"}}}`},
		{"invalid kind", `{"capabilities": {"cli:a": {"kind": "bogus", "access": "read"}}}`},
	}
	for _, tc := range badOverlays {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(base, []byte(tc.json)); err == nil {
				t.Fatalf("Load(%s) succeeded, want error", tc.name)
			}
		})
	}
	if _, err := Load([]capability.Capability{base[0], base[0]}, nil); err == nil {
		t.Fatal("Load accepted duplicate default ids")
	}
}
