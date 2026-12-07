package registry

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestServedModelMappingsRoundTrip(t *testing.T) {
	dots := ProviderSpec{Options: map[string]any{"model_version_dots": true}}
	prefix := ProviderSpec{Options: map[string]any{"model_prefix": "ws-"}}
	for _, tc := range []struct {
		spec            ProviderSpec
		catalog, served route.ModelID
	}{
		{dots, "claude-opus-5-5", "claude-opus-5.5"},
		{dots, "model-3-5-1", "model-3.5.1"}, // adjacent separators share a digit
		{dots, "o4-mini", "o4-mini"},
		{prefix, "claude-opus-5-5", "ws-claude-opus-5-5"},
		{ProviderSpec{}, "plain", "plain"},
	} {
		if got := ServedModel(tc.spec, tc.catalog); got != tc.served {
			t.Errorf("ServedModel(%q) = %q, want %q", tc.catalog, got, tc.served)
		}
		if got := CatalogModel(tc.spec, tc.served); got != tc.catalog {
			t.Errorf("CatalogModel(%q) = %q, want %q", tc.served, got, tc.catalog)
		}
	}
}

// A listing decides between the prefixed id and a workspace's own endpoint of the same bare name.
func TestServedInKeepsAWorkspaceEndpointID(t *testing.T) {
	prefix := ProviderSpec{Options: map[string]any{"model_prefix": "ws-"}}
	listed := []route.ModelID{"ws-claude-opus-5-5", "own-endpoint", "both", "ws-both"}
	for model, want := range map[route.ModelID]route.ModelID{
		"claude-opus-5-5": "ws-claude-opus-5-5",
		"own-endpoint":    "own-endpoint",
		"both":            "ws-both",
		"unlisted":        "ws-unlisted",
	} {
		if got := ServedIn(prefix, model, listed); got != want {
			t.Errorf("ServedIn(%q) = %q, want %q", model, got, want)
		}
	}
	if got := ServedIn(prefix, "own-endpoint", nil); got != "ws-own-endpoint" {
		t.Errorf("without a listing ServedIn = %q, want the mapped id", got)
	}
}
