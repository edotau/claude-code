package assets

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
)

// SettingsEnv names the session's settings snapshot file; the Claude launcher sets it and every child inherits it.
const SettingsEnv = "CLAUDE_CODE_SETTINGS"

// MergeSettings layers upper over lower the way Claude Code layers --settings over user settings: an upper scalar
// wins, objects merge per key, and arrays keep lower's items followed by upper's items not already present.
func MergeSettings(lower, upper []byte) ([]byte, error) {
	var lo, up map[string]any
	if err := json.Unmarshal(lower, &lo); err != nil {
		return nil, fmt.Errorf("lower settings: %w", err)
	}
	if err := json.Unmarshal(upper, &up); err != nil {
		return nil, fmt.Errorf("upper settings: %w", err)
	}
	return json.Marshal(mergeValue(lo, up))
}

func mergeValue(lower, upper any) any {
	switch u := upper.(type) {
	case map[string]any:
		l, ok := lower.(map[string]any)
		if !ok {
			return u
		}
		out := make(map[string]any, len(l)+len(u))
		maps.Copy(out, l)
		for k, v := range u {
			out[k] = mergeValue(l[k], v)
		}
		return out
	case []any:
		l, ok := lower.([]any)
		if !ok {
			return u
		}
		out := append([]any{}, l...)
		for _, v := range u {
			if !containsValue(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	return upper
}

func containsValue(list []any, v any) bool {
	for _, x := range list {
		if reflect.DeepEqual(x, v) {
			return true
		}
	}
	return false
}

// EffectiveSettings returns what a running session was given: the snapshot named by SettingsEnv, else LayeredSettings.
func EffectiveSettings(configDir string) ([]byte, error) {
	if path := os.Getenv(SettingsEnv); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s snapshot: %w", SettingsEnv, err)
		}
		return raw, nil
	}
	return LayeredSettings(configDir)
}

// LayeredSettings is what a new launch gets: the embedded template over <configDir>/settings.json (missing = empty).
func LayeredSettings(configDir string) ([]byte, error) {
	user, err := os.ReadFile(filepath.Join(configDir, "settings.json"))
	if errors.Is(err, fs.ErrNotExist) {
		user = []byte("{}")
	} else if err != nil {
		return nil, err
	}
	return MergeSettings(user, settingsTemplate)
}
