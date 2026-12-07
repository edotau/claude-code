package configure_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/store/vault"
)

const testVaultKeyHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func TestOverlayStoreAndRender(t *testing.T) {
	if _, err := configure.New(nil, configure.Options{}); err == nil {
		t.Fatal("New(nil) = nil, want error")
	}
	t.Setenv(vault.EnvKeyVar, testVaultKeyHex)
	store, _, _, err := vault.Init(t.Context(), vault.Options{Path: filepath.Join(t.TempDir(), "vault.db")})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ed, err := configure.New(store, configure.Options{})
	if err != nil {
		t.Fatalf("configure.New: %v", err)
	}
	validYAML := []byte("- model: sample-model\n  provider: sample\n  effective_from: \"2026-01-01T00:00:00Z\"\n  input: 100\n  output: 200\n")
	changed, err := ed.StoreOverlay(configure.Prices, validYAML)
	if err != nil || !changed {
		t.Fatalf("StoreOverlay() = (%v, %v), want (true, nil)", changed, err)
	}
	if changed, err := ed.StoreOverlay(configure.Prices, validYAML); err != nil || changed {
		t.Fatalf("repeat StoreOverlay() = (%v, %v), want (false, nil)", changed, err)
	}
	rendered, found, err := ed.RenderOverlay(configure.Prices)
	if err != nil || !found || !strings.Contains(string(rendered), "sample-model") {
		t.Fatalf("RenderOverlay() = (%q, %v, %v), want stored model", rendered, found, err)
	}
	badYAML := []byte("- model: sample-model\n  unknown_field: 1\n")
	if _, err := ed.StoreOverlay(configure.Prices, badYAML); !errors.As(err, new(*configure.DecodeError)) {
		t.Fatalf("StoreOverlay(unknown field) err = %v, want *DecodeError", err)
	}
	if _, err := ed.StoreOverlay(configure.Kind("bogus"), validYAML); err == nil {
		t.Fatal("StoreOverlay(bogus) = nil, want error")
	}
}
