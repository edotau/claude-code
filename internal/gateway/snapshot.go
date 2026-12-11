package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// settingsSnapshot freezes this launch's settings with the caller's --settings on top and the picker limited to
// available; disableRemote turns off remoteControlAtStartup when the session does not run on a live claude.ai login.
func settingsSnapshot(args, available []string, disableRemote, dryRun bool) (string, []string, error) {
	caller, rest, err := takeSettingsFlag(args)
	if err != nil {
		return "", nil, err
	}
	opts := vendorcfg.ClaudeSnapshotOptions{AvailableModels: available, DisableRemoteControl: disableRemote}
	path, err := vendorcfg.ClaudeSnapshotWith(caller, opts, dryRun)
	return path, rest, err
}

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
