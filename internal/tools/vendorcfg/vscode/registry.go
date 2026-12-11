package vscode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// ExtensionHealth describes symlink, .obsolete, and extensions.json registration state for one linked extension.
type ExtensionHealth struct {
	ExtensionsDir    string `json:"extensions_dir"`
	ID               string `json:"id"`
	Identifier       string `json:"identifier"`
	Version          string `json:"version"`
	StageDir         string `json:"stage_dir"`
	LinkPath         string `json:"link_path"`
	Linked           bool   `json:"linked"`
	Obsolete         bool   `json:"obsolete"`
	InExtensionsJSON bool   `json:"in_extensions_json"`
	Repaired         bool   `json:"repaired,omitempty"`
}

// Healthy reports whether the extension symlink exists, is not marked obsolete, and is registered in extensions.json.
func (h ExtensionHealth) Healthy() bool {
	return h.Linked && !h.Obsolete && h.InExtensionsJSON
}

// ExpectedExtensions collects the harness-managed VS Code extensions present under configDir and stateDir.
func ExpectedExtensions(configDir, stateDir string) ([]ExtensionResult, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("vscode: config directory is required")
	}
	var out []ExtensionResult
	if res, ok, err := expectedDatabricks(configDir, stateDir); err != nil {
		return nil, err
	} else if ok {
		out = append(out, res)
	}
	for _, name := range []string{"agents-view", "claude-code-agents"} {
		src := filepath.Join(configDir, "vscode", name)
		pkg := filepath.Join(src, "package.json")
		if _, err := os.Stat(pkg); errors.Is(err, os.ErrNotExist) {
			continue
		}
		_, id, err := readExtensionManifest(pkg)
		if err != nil {
			return nil, err
		}
		out = append(out, ExtensionResult{ID: id, StageDir: src})
	}
	return out, nil
}

func expectedDatabricks(configDir, stateDir string) (ExtensionResult, bool, error) {
	stageDir := filepath.Join(stateDir, "harness", "vscode", "databricks-models")
	stagedPkg := filepath.Join(stageDir, "package.json")
	if _, err := os.Stat(stagedPkg); err == nil {
		_, id, err := readExtensionManifest(stagedPkg)
		return ExtensionResult{ID: id, StageDir: stageDir}, err == nil, err
	}
	srcPkg := filepath.Join(configDir, "vscode", "databricks-models", "package.json")
	if _, err := os.Stat(srcPkg); errors.Is(err, os.ErrNotExist) {
		return ExtensionResult{}, false, nil
	}
	_, id, err := readExtensionManifest(srcPkg)
	return ExtensionResult{ID: id, StageDir: stageDir}, err == nil, err
}

// InspectExtensions checks symlink, .obsolete, and extensions.json status across every existing VS Code extensions dir.
func InspectExtensions(home string, expected []ExtensionResult) ([]ExtensionHealth, error) {
	if strings.TrimSpace(home) == "" {
		return nil, errors.New("vscode: home directory is required")
	}
	var out []ExtensionHealth
	for _, extDir := range existingExtensionDirs(home) {
		rows, err := inspectDir(extDir, expected)
		if err != nil {
			return out, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// RepairExtensions restores symlinks, removes .obsolete flags, and updates extensions.json atomically.
func RepairExtensions(home string, expected []ExtensionResult) ([]ExtensionHealth, error) {
	if strings.TrimSpace(home) == "" {
		return nil, errors.New("vscode: home directory is required")
	}
	var out []ExtensionHealth
	for _, extDir := range existingExtensionDirs(home) {
		rows, err := repairDir(extDir, expected)
		if err != nil {
			return out, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

func existingExtensionDirs(home string) []string {
	var dirs []string
	for _, dir := range extensionDirs(home) {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func inspectDir(extDir string, expected []ExtensionResult) ([]ExtensionHealth, error) {
	obsolete, err := readObsoleteMap(filepath.Join(extDir, ".obsolete"))
	if err != nil {
		return nil, err
	}
	entries, err := readExtensionsIndex(filepath.Join(extDir, "extensions.json"))
	if err != nil {
		return nil, err
	}
	rows := make([]ExtensionHealth, 0, len(expected))
	for _, exp := range expected {
		ident, ver := resolveExtensionIdentity(exp.ID, exp.StageDir)
		linkPath := filepath.Join(extDir, exp.ID)
		rows = append(rows, ExtensionHealth{
			ExtensionsDir:    extDir,
			ID:               exp.ID,
			Identifier:       ident,
			Version:          ver,
			StageDir:         exp.StageDir,
			LinkPath:         linkPath,
			Linked:           linkMatches(linkPath, exp.StageDir),
			Obsolete:         obsolete[exp.ID],
			InExtensionsJSON: hasExtensionEntry(entries, ident, exp.ID, linkPath),
		})
	}
	return rows, nil
}

func repairDir(extDir string, expected []ExtensionResult) ([]ExtensionHealth, error) {
	before, err := inspectDir(extDir, expected)
	if err != nil {
		return nil, err
	}
	for _, exp := range expected {
		if exp.StageDir == "" {
			continue
		}
		if _, err := os.Stat(exp.StageDir); err != nil {
			continue
		}
		if _, err := linkIntoExtensionsDir(extDir, extensionPrefix(exp.ID), exp.ID, exp.StageDir); err != nil {
			return nil, err
		}
	}
	if err := cleanObsolete(extDir, expected); err != nil {
		return nil, err
	}
	if err := syncExtensionsIndex(extDir, expected); err != nil {
		return nil, err
	}
	after, err := inspectDir(extDir, expected)
	if err != nil {
		return nil, err
	}
	for i := range after {
		if i < len(before) && !before[i].Healthy() && after[i].Healthy() {
			after[i].Repaired = true
		}
	}
	return after, nil
}

func linkMatches(linkPath, stageDir string) bool {
	if stageDir == "" {
		return false
	}
	cur, err := os.Readlink(linkPath)
	if err != nil || cur != stageDir {
		return false
	}
	_, err = os.Stat(stageDir)
	return err == nil
}

// resolveExtensionIdentity reads publisher.name and version from package.json first so prerelease tags survive.
func resolveExtensionIdentity(id, stageDir string) (identifier, version string) {
	if stageDir != "" {
		if manifest, _, err := readExtensionManifest(filepath.Join(stageDir, "package.json")); err == nil {
			pub, _ := manifest["publisher"].(string)
			name, _ := manifest["name"].(string)
			ver, _ := manifest["version"].(string)
			if pub != "" && name != "" && ver != "" {
				return pub + "." + name, ver
			}
		}
	}
	return splitExtensionID(id)
}

func splitExtensionID(id string) (identifier, version string) {
	dot := strings.IndexByte(id, '.')
	start := max(dot+1, 0)
	for i := len(id) - 1; i >= start; i-- {
		if id[i] == '-' && isSemverPrefix(id[i+1:]) {
			return id[:i], id[i+1:]
		}
	}
	idx := strings.LastIndex(id, "-")
	if idx <= 0 || idx == len(id)-1 {
		return id, ""
	}
	return id[:idx], id[idx+1:]
}

func isSemverPrefix(s string) bool {
	parts := 0
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			continue
		}
		if c == '.' && digits > 0 && parts < 2 {
			parts++
			digits = 0
			continue
		}
		return parts == 2 && digits > 0 && (c == '-' || c == '+')
	}
	return parts == 2 && digits > 0
}

func readObsoleteMap(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("vscode: read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]bool{}, nil
	}
	var out map[string]bool
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("vscode: parse %s: %w", path, err)
	}
	return out, nil
}

func cleanObsolete(extDir string, expected []ExtensionResult) error {
	path := filepath.Join(extDir, ".obsolete")
	obsolete, err := readObsoleteMap(path)
	if err != nil || len(obsolete) == 0 {
		return err
	}
	changed := false
	for _, exp := range expected {
		if obsolete[exp.ID] {
			delete(obsolete, exp.ID)
			changed = true
		}
		prefix := extensionPrefix(exp.ID)
		for k := range obsolete {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			if _, statErr := os.Lstat(filepath.Join(extDir, k)); errors.Is(statErr, os.ErrNotExist) {
				delete(obsolete, k)
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(obsolete)
	if err != nil {
		return fmt.Errorf("vscode: encode %s: %w", path, err)
	}
	return fsx.WriteAtomic(path, raw, 0o644)
}

type indexEntryMeta struct {
	Identifier struct {
		ID string `json:"id"`
	} `json:"identifier"`
	Location struct {
		Path string `json:"path"`
	} `json:"location"`
	RelativeLocation string `json:"relativeLocation"`
}

func readExtensionsIndex(path string) ([]json.RawMessage, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("vscode: read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("vscode: parse %s: %w", path, err)
	}
	return entries, nil
}

func hasExtensionEntry(entries []json.RawMessage, identifier, id, linkPath string) bool {
	for _, raw := range entries {
		var meta indexEntryMeta
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		if !strings.EqualFold(meta.Identifier.ID, identifier) || meta.RelativeLocation != id {
			continue
		}
		if meta.Location.Path == "" || meta.Location.Path == linkPath {
			return true
		}
	}
	return false
}

func syncExtensionsIndex(extDir string, expected []ExtensionResult) error {
	path := filepath.Join(extDir, "extensions.json")
	entries, err := readExtensionsIndex(path)
	if err != nil {
		return err
	}
	changed := false
	for _, exp := range expected {
		linkPath := filepath.Join(extDir, exp.ID)
		if !linkMatches(linkPath, exp.StageDir) {
			continue
		}
		ident, ver := resolveExtensionIdentity(exp.ID, exp.StageDir)
		if hasExtensionEntry(entries, ident, exp.ID, linkPath) {
			continue
		}
		rawEntry, err := marshalExtensionEntry(ident, ver, exp.ID, linkPath)
		if err != nil {
			return err
		}
		entries = upsertExtensionEntry(entries, ident, rawEntry)
		changed = true
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("vscode: encode %s: %w", path, err)
	}
	return fsx.WriteAtomic(path, raw, 0o644)
}

func marshalExtensionEntry(identifier, version, id, linkPath string) (json.RawMessage, error) {
	doc := map[string]any{
		"identifier": map[string]any{"id": identifier},
		"version":    version,
		"location": map[string]any{
			"$mid":   1,
			"path":   linkPath,
			"scheme": "file",
		},
		"relativeLocation": id,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("vscode: encode extension entry %s: %w", id, err)
	}
	return raw, nil
}

func upsertExtensionEntry(entries []json.RawMessage, identifier string, rawEntry json.RawMessage) []json.RawMessage {
	for i, raw := range entries {
		var meta indexEntryMeta
		if json.Unmarshal(raw, &meta) == nil && strings.EqualFold(meta.Identifier.ID, identifier) {
			entries[i] = rawEntry
			return entries
		}
	}
	return append(entries, rawEntry)
}
