package vscode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// extensionHome is a claude home with the extension source; it skips where symlinks need privileges (Windows).
func extensionHome(t *testing.T) string {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Helper()
	home := t.TempDir()
	if err := os.Symlink(home, filepath.Join(home, "probe")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Remove(filepath.Join(home, "probe")); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(home, "vscode", "databricks-models")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "package.json"), []byte(`{"publisher":"claude-code","name":"databricks-models","version":"0.1.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return home
}

// testExtensionDir is the folder name extensionHome's manifest yields.
const testExtensionDir = "claude-code.databricks-models-0.1.0"

func TestLinkExtensionCreatesSymlink(t *testing.T) {
	claudeHome := extensionHome(t)
	extensionsDir := filepath.Join(t.TempDir(), "extensions")

	result, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, false)
	if err != nil {
		t.Fatalf("linkExtension: %v", err)
	}
	if !result.Changed {
		t.Fatal("expected Changed=true on first link")
	}
	target, err := os.Readlink(result.Target)
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	want := filepath.Join(claudeHome, "vscode", "databricks-models")
	if target != want {
		t.Errorf("symlink -> %q, want %q", target, want)
	}
}

func TestLinkExtensionIsIdempotent(t *testing.T) {
	claudeHome := extensionHome(t)
	extensionsDir := filepath.Join(t.TempDir(), "extensions")

	if _, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, false); err != nil {
		t.Fatalf("first link: %v", err)
	}
	result, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, false)
	if err != nil {
		t.Fatalf("second link: %v", err)
	}
	if result.Changed {
		t.Error("a second link to the same source must report Changed=false")
	}
}

func TestLinkExtensionCheckReportsDriftWithoutWriting(t *testing.T) {
	claudeHome := extensionHome(t)
	extensionsDir := filepath.Join(t.TempDir(), "extensions")

	result, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, true)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if !result.Changed {
		t.Error("--check on a missing link must report drift")
	}
	if _, err := os.Lstat(result.Target); err == nil {
		t.Error("--check must not create the symlink")
	}
}

func TestLinkExtensionReplacesAStaleTarget(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	claudeHome := extensionHome(t)
	extensionsDir := filepath.Join(t.TempDir(), "extensions")
	if err := os.MkdirAll(extensionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(extensionsDir, testExtensionDir)
	if err := os.Symlink(filepath.Join(t.TempDir(), "somewhere-else"), stale); err != nil {
		t.Fatal(err)
	}

	result, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, false)
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if !result.Changed {
		t.Error("replacing a stale target must report Changed=true")
	}
	target, err := os.Readlink(result.Target)
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if want := filepath.Join(claudeHome, "vscode", "databricks-models"); target != want {
		t.Errorf("symlink -> %q, want %q", target, want)
	}
}

func TestDefaultExtensionsDirPrefersVSCodeServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".vscode-server"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := extensionsGOOS
	t.Cleanup(func() { extensionsGOOS = orig })
	for goos, want := range map[string]string{
		"linux":  filepath.Join(home, ".vscode-server", "extensions"),
		"darwin": filepath.Join(home, ".vscode", "extensions"),
	} {
		extensionsGOOS = goos
		dir, err := defaultExtensionsDir()
		if err != nil {
			t.Fatalf("%s: defaultExtensionsDir: %v", goos, err)
		}
		if dir != want {
			t.Errorf("%s: got %q, want %q", goos, dir, want)
		}
	}
}

func TestDefaultExtensionsDirFallsBackToDesktopClient(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := defaultExtensionsDir()
	if err != nil {
		t.Fatalf("defaultExtensionsDir: %v", err)
	}
	want := filepath.Join(home, ".vscode", "extensions")
	if dir != want {
		t.Errorf("got %q, want %q", dir, want)
	}
}

func TestLinkExtensionCheckRejectsDeletedSource(t *testing.T) {
	home := extensionHome(t)
	extensions := t.TempDir()
	if _, err := linkExtension(filepath.Join(home, "vscode", "databricks-models"), extensions, false); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, "vscode", "databricks-models")); err != nil {
		t.Fatal(err)
	}
	_, err := linkExtension(filepath.Join(home, "vscode", "databricks-models"), extensions, true)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check of dangling matching link = %v, want missing-source error", err)
	}
}

// A Chtimes failure in bumpManifestScan reaches the caller unchanged, naming the extension source.
func TestLinkExtensionPropagatesChtimesError(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	claudeHome := extensionHome(t)
	extensionsDir := t.TempDir()
	source := filepath.Join(claudeHome, "vscode", "databricks-models")
	if err := os.Symlink(source, filepath.Join(extensionsDir, testExtensionDir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	injected := errors.New("chtimes refused")
	var touched string
	orig := chtimes
	chtimes = func(name string, _, _ time.Time) error { touched = name; return injected }
	t.Cleanup(func() { chtimes = orig })

	if _, err := linkExtension(filepath.Join(claudeHome, "vscode", "databricks-models"), extensionsDir, false); !errors.Is(err, injected) {
		t.Fatalf("linkExtension = %v, want the chtimes error", err)
	}
	if touched != source {
		t.Fatalf("chtimes(%q), want the extension source %q", touched, source)
	}
}

// stagedManifest is the staged package.json's vendors and vendor -> profile map.
type stagedManifest struct {
	Contributes struct {
		LanguageModelChatProviders []struct{ Vendor, DisplayName string }
	}
	DatabricksProfiles map[string]string
}

// writeVendorSource writes a manifest contributing the Databricks vendor plus an extension.js under src.
func writeVendorSource(t *testing.T, src string) {
	t.Helper()
	manifest := `{"publisher":"claude-code","name":"databricks-models","version":"0.1.0",` +
		`"contributes":{"languageModelChatProviders":[{"vendor":"claude-code-databricks","displayName":"x"}]}}`
	for name, body := range map[string]string{"package.json": manifest, "extension.js": ""} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readStaged decodes target's package.json and fails when extension.js was not linked beside it.
func readStaged(t *testing.T, target string) stagedManifest {
	t.Helper()
	var got stagedManifest
	raw, err := os.ReadFile(filepath.Join(target, "package.json"))
	if err != nil || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("staged manifest: %s %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(target, "extension.js")); err != nil {
		t.Fatalf("staged dir misses extension.js: %v", err)
	}
	return got
}

// The Databricks vendor stages one "[PROFILE] Databricks" vendor per profile; check mode sees a profile change.
func TestLinkExtensionStagesOneVendorPerProfile(t *testing.T) {
	claudeHome := extensionHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	orig := listProfiles
	t.Cleanup(func() { listProfiles = orig })
	listProfiles = func() ([]string, error) { return []string{"dev", "Team_B", "-54eam-5f-42"}, nil }
	src := filepath.Join(claudeHome, "vscode", "databricks-models")
	writeVendorSource(t, src)
	extensionsDir := filepath.Join(t.TempDir(), "extensions")
	res, err := linkExtension(src, extensionsDir, false)
	if err != nil || !res.Changed {
		t.Fatalf("link = %+v, %v", res, err)
	}
	got := readStaged(t, res.Target)
	vendors := got.Contributes.LanguageModelChatProviders
	want := []struct{ Vendor, DisplayName string }{{"claude-code-databricks-dev", "[DEV] Databricks"},
		{"claude-code-databricks--54eam-5f-42", "[TEAM_B] Databricks"},
		{"claude-code-databricks--2d54eam-2d5f-2d42", "[-54EAM-5F-42] Databricks"}}
	if !slices.Equal(vendors, want) || len(got.DatabricksProfiles) != 3 {
		t.Fatalf("staged vendors = %+v, profiles %v", vendors, got.DatabricksProfiles)
	}
	if res, err := linkExtension(src, extensionsDir, true); err != nil || res.Changed {
		t.Fatalf("check right after staging = %+v, %v; want in sync", res, err)
	}
	if err := os.WriteFile(filepath.Join(src, "lib.js"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := linkExtension(src, extensionsDir, true); err != nil || !res.Changed {
		t.Fatalf("check after a new source entry = %+v, %v; want Changed", res, err)
	}
	if _, err := linkExtension(src, extensionsDir, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "lib.js")); err != nil {
		t.Fatal(err)
	}
	if res, err := linkExtension(src, extensionsDir, true); err != nil || !res.Changed {
		t.Fatalf("check after a removed source entry = %+v, %v; want Changed", res, err)
	}
}

func TestTargetExtensionsDirsIncludesAntigravityWhenPresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dirs, err := targetExtensionsDirs("")
	if err != nil || len(dirs) != 1 {
		t.Fatalf("without antigravity dir = (%v, %v), want 1 dir", dirs, err)
	}
	agy := filepath.Join(home, ".antigravity-ide", "extensions")
	if err := os.MkdirAll(agy, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs, err = targetExtensionsDirs("")
	if err != nil || len(dirs) != 2 || dirs[1] != agy {
		t.Fatalf("with antigravity dir = (%v, %v), want [..., %q]", dirs, err, agy)
	}
	explicit := t.TempDir()
	if got, err := targetExtensionsDirs(explicit); err != nil || len(got) != 1 || got[0] != explicit {
		t.Fatalf("explicit = (%v, %v), want [%q]", got, err, explicit)
	}
}
