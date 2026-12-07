package opencode

import (
	"errors"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// An unmappable provider fails the start with a usage error rather than silently dropping the model.
func TestModelRefUnmappableFailsExplicitly(t *testing.T) {
	for name, provider := range map[string]func(route.Resolved) string{
		"empty provider id":   func(route.Resolved) string { return "" },
		"slashed provider id": func(route.Resolved) string { return "dbx/gateway" },
	} {
		t.Run(name, func(t *testing.T) {
			r := route.Resolved{Provider: route.ProviderDatabricks, Model: "meta/llama-4-maverick"}
			got, err := (&Driver{provider: provider}).modelRef(r)
			if got != nil || err == nil {
				t.Fatalf("modelRef = %+v, %v; want an error", got, err)
			}
			var se startError
			if !errors.As(err, &se) || se.Kind() != status.ErrUsage {
				t.Fatalf("error %v should be a usage startError", err)
			}
			if msg := err.Error(); !strings.Contains(msg, `"meta/llama-4-maverick"`) || !strings.Contains(msg, `"databricks"`) {
				t.Fatalf("error %q should name the model and provider", msg)
			}
		})
	}
}
