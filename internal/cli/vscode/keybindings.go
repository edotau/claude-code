package vscode

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// keybindingsGOOS picks defaultKeybindingsDest's platform branch; tests swap it to run every branch on any host.
var keybindingsGOOS = runtime.GOOS

// defaultKeybindingsDest returns the local User keybindings.json; skip is true on a headless vscode-server box.
func defaultKeybindingsDest() (dest string, skip bool, note string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false, "", err
	}
	switch keybindingsGOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Code", "User", "keybindings.json"), false, "", nil
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "Code", "User", "keybindings.json"), false, "", nil
	default:
		clientDir := filepath.Join(home, ".config", "Code", "User")
		if _, statErr := os.Stat(clientDir); statErr != nil {
			if _, serverErr := os.Stat(filepath.Join(home, ".vscode-server")); serverErr == nil {
				return "", true, "no local VS Code client found (only ~/.vscode-server); keybindings are UI-side, skipping", nil
			}
		}
		return filepath.Join(clientDir, "keybindings.json"), false, "", nil
	}
}

// syncKeybindings merges the embedded keybindings template into dest, a JSONC array. check mirrors syncSettings.
func syncKeybindings(template, dest string, check bool) (mergeResult, error) {
	rawTemplate := assets.VSCodeKeybindingsTemplate()
	if template != "" {
		b, err := os.ReadFile(template)
		if err != nil {
			return mergeResult{}, err
		}
		rawTemplate = b
	}
	var overlay []map[string]any
	if err := json.Unmarshal(textutil.StripJSONC(rawTemplate), &overlay); err != nil {
		return mergeResult{}, fmt.Errorf("keybindings template: %w", err)
	}
	overlay = forPlatform(overlay, keybindingsGOOS)
	var result mergeResult
	err := withLock("vscode-keybindings.lock", dest, check, func() (mergeErr error) {
		result, mergeErr = mergeKeybindings(dest, overlay, check)
		return mergeErr
	})
	return result, err
}

// platformKeys are the per-OS fields of an extension's keybinding contribution; keybindings.json reads only "key".
var platformKeys = map[string]string{"darwin": "mac", "windows": "win", "linux": "linux"}

// forPlatform writes each entry's goos field into "key" and drops every per-OS field, which keybindings.json ignores.
func forPlatform(entries []map[string]any, goos string) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		c := maps.Clone(e)
		if k, ok := c[platformKeys[goos]].(string); ok {
			c["key"] = k
		}
		for _, f := range platformKeys {
			delete(c, f)
		}
		out = append(out, c)
	}
	return out
}

func mergeKeybindings(dest string, overlay []map[string]any, check bool) (mergeResult, error) {
	var base []map[string]any
	rawBase, err := readBase(dest, "keybindings", &base)
	if err != nil {
		return mergeResult{}, err
	}
	merged := mergeKeybindingEntries(base, overlay)
	if reflect.DeepEqual(base, merged) {
		return mergeResult{}, nil
	}
	if check {
		return mergeResult{Changed: true}, nil
	}
	body, err := marshalJSONC(merged, retainedComments(rawBase))
	if err != nil {
		return mergeResult{}, err
	}
	return writeGuarded(dest, "keybindings", rawBase, body)
}

// mergeKeybindingEntries replaces matching template entries in place and appends the rest, leaving user entries alone.
func mergeKeybindingEntries(base, overlay []map[string]any) []map[string]any {
	merged := make([]map[string]any, len(base))
	copy(merged, base)
	for _, entry := range overlay {
		if at := slices.IndexFunc(merged, func(existing map[string]any) bool { return keybindingMatch(existing, entry) }); at >= 0 {
			merged[at] = entry
			continue
		}
		merged = append(merged, entry)
	}
	return merged
}

// keybindingMatch keys on command + profileName, falling back to a deep args comparison.
func keybindingMatch(a, b map[string]any) bool {
	if a["command"] != b["command"] {
		return false
	}
	am, _ := a["args"].(map[string]any)
	bm, _ := b["args"].(map[string]any)
	if am != nil && bm != nil {
		if profile, ok := bm["profileName"]; ok {
			return am["profileName"] == profile
		}
	}
	return reflect.DeepEqual(a["args"], b["args"])
}

// Rebuilt JSON keeps every original comment in order in its header, including comments inside replaced entries.
func retainedComments(raw []byte) string {
	var comments []string
	for i := 0; i < len(raw); {
		next := skipToken(raw, i)
		if raw[i] == '/' && next > i {
			comments = append(comments, string(raw[i:next]))
		}
		i = max(i+1, next)
	}
	return strings.Join(comments, "\n")
}

func marshalJSONC(entries any, leading string) ([]byte, error) {
	arr, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return nil, err
	}
	if leading != "" {
		arr = append([]byte(leading+"\n"), arr...)
	}
	return append(arr, '\n'), nil
}
