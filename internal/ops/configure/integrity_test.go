package configure_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/store/vault"
)

const testVaultKeyHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func TestFormatSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"b":1,"a":2}`), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	res, err := configure.Format(path)
	if err != nil || !res.Changed {
		t.Fatalf("Format() = (%+v, %v), want Changed=true", res, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read formatted: %v", err)
	}
	want := "{\n  \"b\": 1,\n  \"a\": 2\n}\n"
	if string(got) != want {
		t.Fatalf("formatted = %q, want %q", got, want)
	}
	if again, err := configure.Format(path); err != nil || again.Changed {
		t.Fatalf("second Format() = (%+v, %v), want Changed=false", again, err)
	}
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := configure.Format(badPath); err == nil {
		t.Fatal("Format(invalid JSON) = nil, want error")
	}
}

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

func TestThemePlanApplyRevert(t *testing.T) {
	dir := t.TempDir()
	themeDir, targetDir, backupsDir := filepath.Join(dir, "theme"), filepath.Join(dir, "tool"), filepath.Join(dir, "backups")
	for _, d := range []string{themeDir, targetDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origJSON := []byte("{\"existing\":true,\"theme\":\"old\"}\n")
	origConf := []byte("font-size = 14\ntheme = old\n")
	jsonTarget, confTarget := filepath.Join(targetDir, "gemini.json"), filepath.Join(targetDir, "ghostty.conf")
	for p, data := range map[string][]byte{
		filepath.Join(themeDir, "gemini.json"):  []byte(`{"theme":"solar"}`),
		filepath.Join(themeDir, "ghostty.conf"): []byte("theme = solar\n"),
		jsonTarget:                              origJSON,
		confTarget:                              origConf,
	} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	targets := []configure.ThemeTarget{
		{Source: "gemini.json", Tool: "gemini", Path: jsonTarget, Kind: configure.ThemeKeys},
		{Source: "ghostty.conf", Tool: "ghostty", Path: confTarget, Kind: configure.ThemeLines},
	}
	plan, err := configure.ThemePlan(themeDir, targets)
	if err != nil || len(plan) != 2 || plan[0].Action != configure.ThemeChange || plan[1].Action != configure.ThemeChange {
		t.Fatalf("ThemePlan() = (%+v, %v), want 2 change edits", plan, err)
	}
	res, err := configure.ThemeApply(plan, backupsDir)
	if err != nil || len(res.Backups) != 2 {
		t.Fatalf("ThemeApply() = (%+v, %v), want 2 backups", res, err)
	}
	if again, err := configure.ThemePlan(themeDir, targets); err != nil || again[0].Action != configure.ThemeKeep || again[1].Action != configure.ThemeKeep {
		t.Fatalf("re-plan = (%+v, %v), want 2 keep edits", again, err)
	}
	if err := configure.ThemeRevert(res); err != nil {
		t.Fatalf("ThemeRevert: %v", err)
	}
	gotJSON, _ := os.ReadFile(jsonTarget)
	gotConf, _ := os.ReadFile(confTarget)
	if !bytes.Equal(gotJSON, origJSON) || !bytes.Equal(gotConf, origConf) {
		t.Fatalf("reverted files mismatch: json=%q conf=%q", gotJSON, gotConf)
	}
}
