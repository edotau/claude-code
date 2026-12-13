package vscode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	defaultDatabricksVendor = "claude-code-databricks"
	defaultDatabricksLabel  = "Claude Code Databricks"
)

// UltraRotateProfile is the virtual picker profile whose requests rotate across verified HTTP pools.
const UltraRotateProfile = "ultra-rotate"

const ultraRotateTabLabel = "[ultra-rotate] - Auto"

// ExtensionResult summarizes a staged per-profile VS Code extension and its linked installation paths.
type ExtensionResult struct {
	ID       string            `json:"id"`
	StageDir string            `json:"stage_dir"`
	Profiles []string          `json:"profiles,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Vendors  map[string]string `json:"vendors,omitempty"`
	Linked   []string          `json:"linked,omitempty"`
}

// ProfileTabLabel formats the Copilot Chat model picker tab label for one Databricks, AI Gateway, or Google profile.
func ProfileTabLabel(profile string) string {
	p := strings.TrimSpace(profile)
	if p == UltraRotateProfile {
		return ultraRotateTabLabel
	}
	if strings.HasPrefix(p, registry.AIGatewayProfilePrefix) {
		return fmt.Sprintf("[%s] - AI Gateway", p)
	}
	return fmt.Sprintf("[%s] - DBX", p)
}

// ProfileCheckTabLabel formats the VS Code tab label from endpoint surface and provider rather than profile prefix.
func ProfileCheckTabLabel(ch dbx.ProfileCheck) string {
	p := strings.TrimSpace(string(ch.Profile))
	if p == UltraRotateProfile {
		return ultraRotateTabLabel
	}
	if ch.Account.Provider == route.ProviderGoogle {
		acct := strings.TrimSpace(ch.Account.Auth.Identity)
		if acct != "" && acct != "user" && acct != "sp" && !strings.EqualFold(strings.TrimPrefix(acct, "@"), p) {
			return fmt.Sprintf("[%s (%s)] - Google", p, acct)
		}
		return fmt.Sprintf("[%s] - Google", p)
	}
	if effectiveVSCodeSurface(ch) == route.SurfaceGateway {
		return fmt.Sprintf("[%s] - AI Gateway", p)
	}
	return ProfileTabLabel(p)
}

// ProfileVendorID returns a unique, deterministic VS Code chat provider vendor id for profile.
func ProfileVendorID(profile string, used map[string]bool) string {
	slug := slugifyProfile(profile)
	candidate := defaultDatabricksVendor + "-" + slug
	if !used[candidate] {
		used[candidate] = true
		return candidate
	}
	sum := sha256.Sum256([]byte(profile))
	candidate = candidate + "-" + hex.EncodeToString(sum[:2])
	used[candidate] = true
	return candidate
}

func slugifyProfile(profile string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(profile)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "profile"
	}
	return out
}

// StageExtensionWithLabels builds a staged copy of databricks-models using optional per-profile display labels.
func StageExtensionWithLabels(srcDir, stageDir string, profiles []string, labels map[string]string) (ExtensionResult, error) {
	if strings.TrimSpace(srcDir) == "" || strings.TrimSpace(stageDir) == "" {
		return ExtensionResult{}, errors.New("vscode: source and stage directories are required")
	}
	manifest, id, err := readExtensionManifest(filepath.Join(srcDir, "package.json"))
	if err != nil {
		return ExtensionResult{}, err
	}
	cleaned, vendors := applyProfileVendors(manifest, profiles, labels)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return ExtensionResult{}, fmt.Errorf("vscode: create stage dir: %w", err)
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return ExtensionResult{}, fmt.Errorf("vscode: marshal manifest: %w", err)
	}
	raw = append(raw, '\n')
	if err := fsx.WriteAtomic(filepath.Join(stageDir, "package.json"), raw, 0o644); err != nil {
		return ExtensionResult{}, fmt.Errorf("vscode: write manifest: %w", err)
	}
	if err := linkStageAssets(srcDir, stageDir); err != nil {
		return ExtensionResult{}, err
	}
	return ExtensionResult{ID: id, StageDir: stageDir, Profiles: cleaned, Labels: labels, Vendors: vendors}, nil
}

// StageExtension builds a staged copy of the databricks-models extension with one chat vendor tab per profile.
func StageExtension(srcDir, stageDir string, profiles []string) (ExtensionResult, error) {
	return StageExtensionWithLabels(srcDir, stageDir, profiles, nil)
}

func readExtensionManifest(pkgPath string) (map[string]any, string, error) {
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return nil, "", fmt.Errorf("vscode: read %s: %w", pkgPath, err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, "", fmt.Errorf("vscode: parse %s: %w", pkgPath, err)
	}
	pub, _ := manifest["publisher"].(string)
	name, _ := manifest["name"].(string)
	ver, _ := manifest["version"].(string)
	if pub == "" || name == "" || ver == "" {
		return nil, "", fmt.Errorf("vscode: %s missing publisher, name, or version", pkgPath)
	}
	return manifest, fmt.Sprintf("%s.%s-%s", pub, name, ver), nil
}

func applyProfileVendors(manifest map[string]any, profiles []string, labels map[string]string) ([]string, map[string]string) {
	contributes, _ := manifest["contributes"].(map[string]any)
	if contributes == nil {
		contributes = map[string]any{}
		manifest["contributes"] = contributes
	}
	seen := map[string]bool{}
	usedVendors := map[string]bool{}
	var cleaned []string
	var providers []map[string]string
	byVendor := map[string]string{}
	for _, p := range profiles {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		vendor := ProfileVendorID(p, usedVendors)
		cleaned = append(cleaned, p)
		byVendor[vendor] = p
		label := labels[p]
		if label == "" {
			label = ProfileTabLabel(p)
		}
		providers = append(providers, map[string]string{
			"vendor":      vendor,
			"displayName": label,
		})
	}
	if len(providers) == 0 {
		contributes["languageModelChatProviders"] = []map[string]string{
			{"vendor": defaultDatabricksVendor, "displayName": defaultDatabricksLabel},
		}
		delete(manifest, "databricksProfiles")
		return nil, nil
	}
	contributes["languageModelChatProviders"] = providers
	manifest["databricksProfiles"] = byVendor
	return cleaned, byVendor
}

func linkStageAssets(srcDir, stageDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("vscode: read %s: %w", srcDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "package.json" || name == "test" || strings.HasPrefix(name, ".") {
			continue
		}
		target := filepath.Join(srcDir, name)
		dest := filepath.Join(stageDir, name)
		if cur, err := os.Readlink(dest); err == nil && cur == target {
			continue
		}
		_ = os.RemoveAll(dest)
		if err := os.Symlink(target, dest); err != nil {
			return fmt.Errorf("vscode: link %s: %w", name, err)
		}
	}
	return nil
}

// LinkSourceExtension reads package.json in srcDir and links srcDir directly into existing VS Code extensions dirs.
func LinkSourceExtension(home, srcDir string) (ExtensionResult, error) {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(srcDir) == "" {
		return ExtensionResult{}, errors.New("vscode: home and source directory are required")
	}
	_, id, err := readExtensionManifest(filepath.Join(srcDir, "package.json"))
	if err != nil {
		return ExtensionResult{}, err
	}
	linked, err := LinkExtension(home, srcDir, id)
	if err != nil {
		return ExtensionResult{ID: id, StageDir: srcDir}, err
	}
	return ExtensionResult{ID: id, StageDir: srcDir, Linked: linked}, nil
}

// LinkExtension symlinks stageDir into every existing VS Code extensions directory under home.
func LinkExtension(home, stageDir, id string) ([]string, error) {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(stageDir) == "" || strings.TrimSpace(id) == "" {
		return nil, errors.New("vscode: home, stage dir, and extension id are required")
	}
	prefix := extensionPrefix(id)
	var linked []string
	for _, dir := range extensionDirs(home) {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		dest, err := linkIntoExtensionsDir(dir, prefix, id, stageDir)
		if err != nil {
			return linked, err
		}
		linked = append(linked, dest)
	}
	return linked, nil
}

func extensionDirs(home string) []string {
	return []string{
		filepath.Join(home, ".vscode", "extensions"),
		filepath.Join(home, ".vscode-insiders", "extensions"),
		filepath.Join(home, ".antigravity-ide", "extensions"),
		filepath.Join(home, ".vscode-server", "extensions"),
		filepath.Join(home, ".vscode-server-insiders", "extensions"),
	}
}

func extensionPrefix(id string) string {
	idx := strings.LastIndex(id, "-")
	if idx <= 0 {
		return id
	}
	return id[:idx+1]
}

func linkIntoExtensionsDir(extDir, prefix, id, stageDir string) (string, error) {
	dest := filepath.Join(extDir, id)
	if matches, err := filepath.Glob(filepath.Join(extDir, prefix+"*")); err == nil {
		for _, old := range matches {
			if old == dest {
				continue
			}
			if fi, err := os.Lstat(old); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(old)
			}
		}
	}
	if cur, err := os.Readlink(dest); err == nil && cur == stageDir {
		return dest, nil
	}
	if fi, err := os.Lstat(dest); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return "", fmt.Errorf("vscode: %s exists and is not a symlink", dest)
		}
		if err := os.Remove(dest); err != nil {
			return "", fmt.Errorf("vscode: remove old link %s: %w", dest, err)
		}
	}
	if err := os.Symlink(stageDir, dest); err != nil {
		return "", fmt.Errorf("vscode: symlink %s -> %s: %w", dest, stageDir, err)
	}
	return dest, nil
}
