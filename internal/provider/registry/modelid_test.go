package registry

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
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

// A listing decides the served id: its own spelling first, then the prefixed id, then a workspace's own endpoint.
func TestServedInReadsTheListing(t *testing.T) {
	prefix := ProviderSpec{Options: map[string]any{"model_prefix": "ws-"}}
	listed := []reach.ServedModel{{ID: "ws-claude-opus-5-5"}, {ID: "own-endpoint"}, {ID: "both"}, {ID: "ws-both"}}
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
	dots := ProviderSpec{Options: map[string]any{"model_version_dots": true}}
	dated := []reach.ServedModel{{ID: "gpt-4-1-2025-04-14", Served: "gpt-4.1-2025-04-14"}, {ID: "claude-opus-5-5", Served: "claude-opus-5.5"}}
	if got := ServedIn(dots, "gpt-4-1-2025-04-14", dated); got != "gpt-4.1-2025-04-14" {
		t.Errorf("a dated id must come back as the listing spelled it, got %q", got)
	}
	if got := ServedIn(dots, "claude-sonnet-5-5", dated); got != "claude-sonnet-5.5" {
		t.Errorf("an unlisted id falls back to the rule, got %q", got)
	}
}
