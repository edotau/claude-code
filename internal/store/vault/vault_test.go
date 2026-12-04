package vault_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	testKeyHex  = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	otherKeyHex = "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"
	secretValue = "opaque-fixture-alpha-99887766"
)

// memKeys stands in for the OS keyring, so rotation and minting never reach a real one.
type memKeys struct {
	mu   sync.Mutex
	keys map[string][]byte
}

func newMemKeys() *memKeys { return &memKeys{keys: map[string][]byte{}} }

func (m *memKeys) Get(_ context.Context, vaultID, kid string) ([]byte, vault.KeySource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key, ok := m.keys[vaultID+"/"+kid]; ok {
		return bytes.Clone(key), vault.KeyKeyring, nil
	}
	return nil, "", vault.ErrKeyNotFound
}

func (m *memKeys) Put(_ context.Context, vaultID, kid string, key []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keys[vaultID+"/"+kid] = bytes.Clone(key)
	return nil
}

// noKeyring reports no keyring, as on a headless host.
type noKeyring struct{}

func (noKeyring) Get(context.Context, string, string) ([]byte, vault.KeySource, error) {
	return nil, "", vault.ErrKeyNotFound
}
func (noKeyring) Put(context.Context, string, string, []byte) error { return vault.ErrKeyringUnavailable }

func initVault(t *testing.T, opts vault.Options) *vault.Store {
	t.Helper()
	s, _, _, err := vault.Init(t.Context(), opts)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSecretsWithEnvKey(t *testing.T) {
	t.Setenv(vault.EnvKeyVar, testKeyHex)
	path := filepath.Join(t.TempDir(), "vault", "harness.db")

	s, minted, source, err := vault.Init(t.Context(), vault.Options{Path: path})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if minted != nil || source != vault.KeyEnv {
		t.Fatalf("Init = minted %v, source %q; want no minted key from %q", minted != nil, source, vault.KeyEnv)
	}
	for _, name := range []string{"zeta", "alpha"} {
		if err := s.SetSecret(t.Context(), name, secretValue+name); err != nil {
			t.Fatalf("SetSecret(%s): %v", name, err)
		}
	}
	if err := s.SetSecret(t.Context(), "", "x"); err == nil {
		t.Fatal("SetSecret with an empty name succeeded")
	}
	if names, _ := s.ListSecrets(); !slices.Equal(names, []string{"alpha", "zeta"}) {
		t.Fatalf("ListSecrets = %q; want sorted names", names)
	}
	if err := s.DeleteSecret(t.Context(), "zeta"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}
	if err := s.DeleteSecret(t.Context(), "zeta"); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("second DeleteSecret = %v; want ErrNotFound", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening resolves the same env key and reads what was sealed.
	s, err = vault.Open(t.Context(), vault.Options{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got, err := s.GetSecret(t.Context(), "alpha"); err != nil || got != secretValue+"alpha" {
		t.Fatalf("GetSecret = %q, %v", got, err)
	}
	if _, err := s.GetSecret(t.Context(), "zeta"); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("GetSecret(deleted) = %v; want ErrNotFound", err)
	}
	_ = s.Close()

	// A different key fails authentication without echoing the plaintext.
	t.Setenv(vault.EnvKeyVar, otherKeyHex)
	s = openVault(t, vault.Options{Path: path})
	_, err = s.GetSecret(t.Context(), "alpha")
	if !errors.Is(err, vault.ErrDecrypt) || strings.Contains(err.Error(), secretValue) {
		t.Fatalf("GetSecret with wrong key = %v; want ErrDecrypt without the value", err)
	}
}

func openVault(t *testing.T, opts vault.Options) *vault.Store {
	t.Helper()
	s, err := vault.Open(t.Context(), opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestEnvAndOverlays(t *testing.T) {
	s := initVault(t, vault.Options{Path: filepath.Join(t.TempDir(), "v.db"), KeyProvider: newMemKeys()})

	if err := s.SetEnv("PLANS_DIR", "/plans"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.GetEnv("PLANS_DIR"); err != nil || !ok || got != "/plans" {
		t.Fatalf("GetEnv = %q, %v, %v", got, ok, err)
	}
	if _, ok, _ := s.GetEnv("UNSET"); ok {
		t.Fatal("GetEnv(UNSET) reported a value")
	}
	if env, _ := s.AllEnv(); len(env) != 1 || env["PLANS_DIR"] != "/plans" {
		t.Fatalf("AllEnv = %v", env)
	}
	if err := s.DeleteEnv("PLANS_DIR"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEnv("PLANS_DIR"); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("second DeleteEnv = %v; want ErrNotFound", err)
	}

	if err := s.SetOverlay("routing", []byte(`{"default":"alpha"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOverlay("broken", []byte(`{"default":`)); err == nil {
		t.Fatal("SetOverlay accepted invalid JSON")
	}
	if names, _ := s.ListOverlays(); !slices.Equal(names, []string{"routing"}) {
		t.Fatalf("ListOverlays = %q; want only the valid overlay", names)
	}
	if raw, ok, err := s.GetOverlay("routing"); err != nil || !ok || string(raw) != `{"default":"alpha"}` {
		t.Fatalf("GetOverlay = %s, %v, %v", raw, ok, err)
	}
}

func TestInitKeyBootstrap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")

	// With no keyring the minted key is returned once, for the caller to show the user.
	s, minted, source, err := vault.Init(t.Context(), vault.Options{Path: path, KeyProvider: noKeyring{}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if source != vault.KeyGenerated || len(minted) != vault.RootKeySize {
		t.Fatalf("Init = %d-byte key from %q; want a %d-byte generated key", len(minted), source, vault.RootKeySize)
	}
	if err := s.SetSecret(t.Context(), "svc", secretValue); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	// Re-initializing a vault holding sealed secrets never mints a replacement key.
	if _, _, _, err := vault.Init(t.Context(), vault.Options{Path: path, KeyProvider: noKeyring{}}); !errors.Is(err, vault.ErrKeyNotFound) {
		t.Fatalf("re-Init without key = %v; want ErrKeyNotFound", err)
	}
	if _, err := vault.Open(t.Context(), vault.Options{Path: filepath.Join(t.TempDir(), "none.db")}); !errors.Is(err, vault.ErrNotInitialized) {
		t.Fatalf("Open(missing) = %v; want ErrNotInitialized", err)
	}
}

func TestRotateKey(t *testing.T) {
	keys := newMemKeys()
	path := filepath.Join(t.TempDir(), "v.db")
	s := initVault(t, vault.Options{Path: path, KeyProvider: keys})
	for _, name := range []string{"one", "two"} {
		if err := s.SetSecret(t.Context(), name, secretValue+name); err != nil {
			t.Fatal(err)
		}
	}
	vaultID := s.Meta().VaultID
	oldKey, _, _ := keys.Get(t.Context(), vaultID, vault.FirstKID)

	kid, count, newKey, err := s.RotateKey(t.Context())
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if kid != "k2" || count != 2 || len(newKey) != vault.RootKeySize || s.Meta().KID != "k2" {
		t.Fatalf("RotateKey = %q, %d, %d-byte key, meta kid %q; want k2, 2, %d", kid, count, len(newKey), s.Meta().KID, vault.RootKeySize)
	}
	if kept, _, err := keys.Get(t.Context(), vaultID, vault.FirstKID); err != nil || !bytes.Equal(kept, oldKey) {
		t.Fatal("rotation touched the previous generation's key")
	}
	_ = s.Close()

	s = openVault(t, vault.Options{Path: path, KeyProvider: keys})
	for _, name := range []string{"one", "two"} {
		if got, err := s.GetSecret(t.Context(), name); err != nil || got != secretValue+name {
			t.Fatalf("GetSecret(%s) after rotation = %q, %v", name, got, err)
		}
	}
	_ = s.Close()

	// The old key no longer opens the re-sealed secrets, and fails cleanly.
	stale := newMemKeys()
	_ = stale.Put(t.Context(), vaultID, "k2", oldKey)
	s = openVault(t, vault.Options{Path: path, KeyProvider: stale})
	if _, err := s.GetSecret(t.Context(), "one"); !errors.Is(err, vault.ErrDecrypt) {
		t.Fatalf("GetSecret with the pre-rotation key = %v; want ErrDecrypt", err)
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	srcKeys := newMemKeys()
	src := initVault(t, vault.Options{Path: filepath.Join(t.TempDir(), "src.db"), KeyProvider: srcKeys})
	if err := src.SetSecret(t.Context(), "svc-token", secretValue); err != nil {
		t.Fatal(err)
	}
	if err := src.SetEnv("PLANS_DIR", "/plans"); err != nil {
		t.Fatal(err)
	}
	if err := src.SetOverlay("routing", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	names := []string{"svc-token", "PLANS_DIR", "routing", "missing"}
	out := filepath.Join(t.TempDir(), "bundle", "export.db")

	rep, err := vault.ExportTo(src, out, names)
	if err != nil {
		t.Fatalf("ExportTo: %v", err)
	}
	if !slices.Equal(rep.Secrets, []string{"svc-token"}) || !slices.Equal(rep.Env, []string{"PLANS_DIR"}) ||
		!slices.Equal(rep.Overlays, []string{"routing"}) || !slices.Equal(rep.Skipped, []string{"missing"}) {
		t.Fatalf("export report = %+v", rep)
	}
	if _, err := vault.ExportTo(src, out, names); err == nil {
		t.Fatal("ExportTo overwrote an existing file")
	}

	dst := initVault(t, vault.Options{Path: filepath.Join(t.TempDir(), "dst.db"), KeyProvider: newMemKeys()})
	badKey := bytes.Repeat([]byte{7}, vault.RootKeySize)
	if _, err := vault.ImportFrom(t.Context(), dst, out, badKey, names); !errors.Is(err, vault.ErrDecrypt) {
		t.Fatalf("ImportFrom with a wrong key = %v; want ErrDecrypt", err)
	}
	if env, _ := dst.AllEnv(); len(env) != 0 {
		t.Fatalf("failed import wrote env %v; want nothing", env)
	}

	srcKey, _, _ := srcKeys.Get(t.Context(), src.Meta().VaultID, src.Meta().KID)
	if _, err := vault.ImportFrom(t.Context(), dst, out, srcKey, names); err != nil {
		t.Fatalf("ImportFrom: %v", err)
	}
	if got, err := dst.GetSecret(t.Context(), "svc-token"); err != nil || got != secretValue {
		t.Fatalf("imported secret = %q, %v", got, err)
	}
	if got, _, _ := dst.GetEnv("PLANS_DIR"); got != "/plans" {
		t.Fatalf("imported env = %q", got)
	}
	if raw, _, _ := dst.GetOverlay("routing"); string(raw) != `{"a":1}` {
		t.Fatalf("imported overlay = %s", raw)
	}
}
