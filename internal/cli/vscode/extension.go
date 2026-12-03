package vscode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// extensionDirName is the folder name VS Code expects (<publisher>.<name>-<version>), read from source's package.json.
func extensionDirName(source string) (string, error) {
	// A link to a deleted source is not in sync: VS Code cannot load the extension through it.
	if _, err := os.Stat(source); err != nil {
		return "", fmt.Errorf("extension source: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(source, "package.json"))
	if err != nil {
		return "", fmt.Errorf("extension manifest: %w", err)
	}
	var m struct{ Publisher, Name, Version string }
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("extension manifest: %w", err)
	}
	if m.Publisher == "" || m.Name == "" || m.Version == "" {
		return "", errors.New("extension manifest: publisher, name and version are required")
	}
	return m.Publisher + "." + m.Name + "-" + m.Version, nil
}

// extensionsRoot is the tracked folder whose subfolders with a package.json are the extensions.
func extensionsRoot(claudeHome string) string {
	return filepath.Join(claudeHome, "vscode")
}

// extensionSources lists the extension folders under the claude home, sorted by name; a missing root is fs.ErrNotExist.
func extensionSources(claudeHome string) ([]string, error) {
	root := extensionsRoot(claudeHome)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
			out = append(out, dir)
		}
	}
	return out, nil
}

// extensionResult reports whether linkExtension changed the symlink, and where it points.
type extensionResult struct {
	Name    string // source folder name
	Changed bool
	Target  string
}

// extensionsGOOS gates defaultExtensionsDir's vscode-server branch; tests swap it to run every branch on any host.
var extensionsGOOS = runtime.GOOS

// defaultExtensionsDir prefers ~/.vscode-server/extensions off darwin/windows, like paths.VSCodeSettings.
func defaultExtensionsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if extensionsGOOS == "darwin" || extensionsGOOS == "windows" {
		return filepath.Join(home, ".vscode", "extensions"), nil
	}
	if info, statErr := os.Stat(filepath.Join(home, ".vscode-server")); statErr == nil && info.IsDir() {
		return filepath.Join(home, ".vscode-server", "extensions"), nil
	}
	return filepath.Join(home, ".vscode", "extensions"), nil
}

// targetExtensionsDirs returns explicit if set, else VS Code's dir plus Antigravity IDE's when present.
func targetExtensionsDirs(explicit string) ([]string, error) {
	if explicit != "" {
		return []string{explicit}, nil
	}
	primary, err := defaultExtensionsDir()
	if err != nil {
		return nil, err
	}
	dirs := []string{primary}
	if home, herr := os.UserHomeDir(); herr == nil {
		agy := filepath.Join(home, ".antigravity-ide", "extensions")
		if info, serr := os.Stat(agy); serr == nil && info.IsDir() && !paths.SamePath(agy, primary) {
			dirs = append(dirs, agy)
		}
	}
	return dirs, nil
}

// linkExtension symlinks the extension folder source into extensionsDir; idempotent, check=true only reports.
func linkExtension(source, extensionsDir string, check bool) (extensionResult, error) {
	name, err := extensionDirName(source)
	if err != nil {
		return extensionResult{}, err
	}
	target := filepath.Join(extensionsDir, name)
	linked, staleManifest, err := stageExtension(source, check)
	if err != nil {
		return extensionResult{}, err
	}
	current, err := os.Readlink(target)
	changed := err != nil || current != linked || staleManifest
	if check {
		return extensionResult{Name: filepath.Base(source), Changed: changed, Target: target}, nil
	}
	if changed {
		if err := replaceLink(extensionsDir, linked, target); err != nil {
			return extensionResult{}, err
		}
	}
	if err := bumpManifestScan(linked); err != nil {
		return extensionResult{}, err
	}
	return extensionResult{Name: filepath.Base(source), Changed: changed, Target: target}, nil
}

// profileVendor is the chat-provider vendor whose contribution expands to one vendor per Databricks profile.
const profileVendor = "claude-code-databricks"

// listProfiles is a seam for tests: the profiles that get their own vendor tab.
var listProfiles = func() ([]string, error) {
	reg, err := providers.Load()
	if err != nil {
		return nil, err
	}
	return servingProfiles(reg), nil
}

// stageExtension is the folder to link: source, or a StateDir copy listing one vendor per profile in package.json.
func stageExtension(source string, check bool) (dir string, stale bool, err error) {
	raw, err := os.ReadFile(filepath.Join(source, "package.json"))
	if err != nil {
		return "", false, fmt.Errorf("extension manifest: %w", err)
	}
	if !bytes.Contains(raw, []byte(`"`+profileVendor+`"`)) {
		return source, false, nil
	}
	profiles, err := listProfiles()
	if err != nil || len(profiles) == 0 {
		return source, false, err
	}
	manifest, err := profileManifest(raw, profiles)
	if err != nil {
		return "", false, err
	}
	dir = filepath.Join(paths.StateDir(), "vscode", filepath.Base(source))
	current, readErr := os.ReadFile(filepath.Join(dir, "package.json"))
	stale = readErr != nil || !bytes.Equal(current, manifest) || !linksInto(source, dir)
	if check {
		return dir, stale, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", false, err
	}
	// one swap at a time: concurrent runs share the .next and .prev siblings
	return dir, stale, paths.WithFileLock(dir, func() error { return writeStaged(source, dir, manifest) })
}

// profileManifest gives each profile a "[PROFILE] Databricks" vendor and maps vendor -> profile in databricksProfiles.
func profileManifest(raw []byte, profiles []string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("extension manifest: %w", err)
	}
	contributes, _ := m["contributes"].(map[string]any)
	if contributes == nil {
		return nil, errors.New("extension manifest: contributes is not an object")
	}
	vendors := make([]any, 0, len(profiles))
	byVendor := map[string]any{}
	for _, p := range profiles {
		v := profileVendor + "-" + vendorSlug(p)
		vendors = append(vendors, map[string]any{"vendor": v, "displayName": "[" + strings.ToUpper(p) + "] Databricks"})
		byVendor[v] = p
	}
	contributes["languageModelChatProviders"] = vendors
	m["databricksProfiles"] = byVendor
	out, err := json.MarshalIndent(m, "", "  ")
	return append(out, '\n'), err
}

// vendorSlug keeps [a-z0-9] and writes every other byte as '-' plus two hex digits: injective, so ids never collide.
func vendorSlug(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if c := p[i]; c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "-%02x", c)
		}
	}
	return b.String()
}

// writeStaged builds the new copy in a sibling, then swaps it in; a failed swap restores the previous copy.
func writeStaged(source, dir string, manifest []byte) error {
	next, prev := dir+".next", dir+".prev"
	for _, d := range []string{next, prev} {
		if err := os.RemoveAll(d); err != nil { // links only: RemoveAll never follows them into source
			return err
		}
	}
	if err := fillStaged(source, next, manifest); err != nil {
		_ = os.RemoveAll(next)
		return err
	}
	if err := os.Rename(dir, prev); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(next, dir); err != nil {
		return errors.Join(err, os.Rename(prev, dir))
	}
	return os.RemoveAll(prev)
}

// linksInto reports whether dir holds exactly a link back to source for each of source's non-manifest entries.
func linksInto(source, dir string) bool {
	want, err := os.ReadDir(source)
	if err != nil {
		return false
	}
	have, err := os.ReadDir(dir)
	if err != nil || len(have) != len(want) { // both hold package.json, which is not a link
		return false
	}
	for _, e := range want {
		if e.Name() == "package.json" {
			continue
		}
		if got, err := os.Readlink(filepath.Join(dir, e.Name())); err != nil || got != filepath.Join(source, e.Name()) {
			return false
		}
	}
	return true
}

// fillStaged writes manifest into a new dir and links every other top-level entry of source beside it.
func fillStaged(source, dir string, manifest []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == "package.json" {
			continue
		}
		if err := os.Symlink(filepath.Join(source, e.Name()), filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "package.json"), manifest, 0o644)
}

// replaceLink points target at source, creating extensionsDir and dropping a stale symlink first.
func replaceLink(extensionsDir, source, target string) error {
	if err := os.MkdirAll(extensionsDir, 0o755); err != nil {
		return err
	}
	if err := removeStaleLink(target); err != nil {
		return err
	}
	return symlinkOrSame(source, target)
}

// removeStaleLink removes target when it is a symlink (this verb's own); a real directory or file is an error.
func removeStaleLink(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s exists and is not a symlink; remove it by hand to link the extension", target)
	}
	return os.Remove(target)
}

// symlinkOrSame creates dst -> src; a concurrent run that already linked it to src is not an error.
func symlinkOrSame(src, dst string) error {
	err := os.Symlink(src, dst)
	if errors.Is(err, fs.ErrExist) {
		if cur, rerr := os.Readlink(dst); rerr == nil && cur == src {
			return nil
		}
	}
	return err
}

// chtimes is os.Chtimes; tests swap it to inject a filesystem failure.
var chtimes = os.Chtimes

// bumpManifestScan touches the extension dir: VS Code caches manifests by dir mtime, which symlink edits never change.
func bumpManifestScan(dir string) error {
	now := time.Now()
	return chtimes(dir, now, now)
}
