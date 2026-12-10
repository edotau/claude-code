package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// settingsSnapshot freezes this launch's settings: the embedded template after launchConditions, with the machine
// fragment and a caller's own --settings merged on top, written once to state/settings/<sha12>.json. Equal content
// shares one file, nothing edits it, and the returned args no longer carry the caller's --settings. A dry run computes
// the path without writing.
func settingsSnapshot(args []string, dryRun bool) (string, []string, error) {
	var doc map[string]any
	if err := json.Unmarshal(assets.SettingsTemplate(), &doc); err != nil {
		return "", nil, fmt.Errorf("settings template: %w", err)
	}
	launchConditions(doc)
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", nil, err
	}
	if raw, err = mergeMachineFragment(raw); err != nil {
		return "", nil, err
	}
	caller, rest, err := takeSettingsFlag(args)
	if err != nil {
		return "", nil, err
	}
	if caller != nil {
		if raw, err = assets.MergeSettings(raw, caller); err != nil {
			return "", nil, fmt.Errorf("--settings: %w", err)
		}
	}
	sum := sha256.Sum256(raw)
	path := filepath.Join(paths.StateDir(), "settings", hex.EncodeToString(sum[:6])+".json")
	if dryRun {
		return path, rest, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := fsx.WriteAtomic(path, raw, 0o600); err != nil {
			return "", nil, err
		}
	} else if err != nil {
		return "", nil, err
	}
	return path, rest, nil
}

// machineFragment is this machine's settings that belong in every snapshot but never in the public repo, such as
// autoMode.environment naming internal hosts; it lives in state, beside the snapshots.
func machineFragment() string { return filepath.Join(paths.StateDir(), "settings", "auto-mode.json") }

// mergeMachineFragment layers machineFragment over the template; a missing file adds nothing.
func mergeMachineFragment(raw []byte) ([]byte, error) {
	frag, err := os.ReadFile(machineFragment())
	if errors.Is(err, os.ErrNotExist) {
		return raw, nil
	} else if err != nil {
		return nil, err
	}
	out, err := assets.MergeSettings(raw, frag)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", machineFragment(), err)
	}
	return out, nil
}

// launchConditions adjusts the template for this launch; a per-launch rule goes here as Go, not in template.json.
// It holds none today: statusLine moved to the user file (owner, 2026-12-10).
func launchConditions(map[string]any) {}

// syncUserSettings keeps the user settings file in the owner's shape at every launch: "model" is removed (/model
// saves its pick there) and each key of assets.UserSettings that is missing is added; a value the owner set stays.
// The other keys keep their order; a symlinked file stays a link.
func syncUserSettings(configDir string) error {
	path, err := filepath.EvalSymlinks(filepath.Join(configDir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	keys, vals, err := orderedObject(raw)
	if err != nil {
		return err
	}
	wantKeys, wantVals, err := orderedObject(assets.UserSettings())
	if err != nil {
		return err
	}
	changed := slices.Contains(keys, "model")
	if changed {
		i := slices.Index(keys, "model")
		keys, vals = slices.Delete(keys, i, i+1), slices.Delete(vals, i, i+1)
	}
	for i, k := range wantKeys {
		if !slices.Contains(keys, k) {
			keys, vals, changed = append(keys, k), append(vals, wantVals[i]), true
		}
	}
	if !changed {
		return nil
	}
	return writeOrderedObject(path, keys, vals)
}

// writeOrderedObject writes keys and raw values as one indented JSON object, keeping the file's mode.
func writeOrderedObject(path string, keys []string, vals []json.RawMessage) error {
	var b bytes.Buffer
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		name, _ := json.Marshal(k)
		b.WriteString(string(name) + ":" + string(vals[i]))
	}
	b.WriteString("}")
	var out bytes.Buffer
	if err := json.Indent(&out, b.Bytes(), "", "  "); err != nil {
		return err
	}
	out.WriteString("\n")
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, out.Bytes(), info.Mode().Perm())
}

// orderedObject splits a JSON object into its keys in file order and their raw values.
func orderedObject(raw []byte) ([]string, []json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, fmt.Errorf("settings.json: not a JSON object")
	}
	var keys []string
	var vals []json.RawMessage
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		keys, vals = append(keys, tok.(string)), append(vals, v)
	}
	return keys, vals, nil
}

// takeSettingsFlag removes --settings <file-or-json> (or --settings=...) from args and returns its JSON.
func takeSettingsFlag(args []string) ([]byte, []string, error) {
	var value string
	found := false
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		name, v, hasVal := strings.Cut(args[i], "=")
		if name != "--settings" || found {
			rest = append(rest, args[i])
			continue
		}
		found = true
		if !hasVal {
			if i+1 >= len(args) {
				return nil, nil, errors.New("--settings needs a file or JSON value")
			}
			i++
			v = args[i]
		}
		value = v
	}
	if !found {
		return nil, args, nil
	}
	if strings.HasPrefix(strings.TrimSpace(value), "{") {
		return []byte(value), rest, nil
	}
	raw, err := os.ReadFile(value)
	if err != nil {
		return nil, nil, fmt.Errorf("--settings: %w", err)
	}
	return raw, rest, nil
}
