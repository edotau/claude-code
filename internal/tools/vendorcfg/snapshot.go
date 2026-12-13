package vendorcfg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ClaudeSnapshotOptions shapes one frozen Claude settings snapshot; zero values keep the template untouched.
type ClaudeSnapshotOptions struct {
	AvailableModels      []string
	DisableRemoteControl bool
}

// ClaudeSnapshot freezes the settings of one headless dispatched Claude leaf: the embedded template after
// launchConditions (disabling remoteControlAtStartup), the machine fragment, then over (a caller's own settings JSON).
func ClaudeSnapshot(over []byte, dryRun bool) (string, error) {
	return ClaudeSnapshotWith(over, ClaudeSnapshotOptions{DisableRemoteControl: true}, dryRun)
}

// ClaudeSnapshotModels is ClaudeSnapshotWith for a launch whose picker is limited to available (settings
// "availableModels"); none leaves the picker unlimited.
func ClaudeSnapshotModels(over []byte, available []string, dryRun bool) (string, error) {
	return ClaudeSnapshotWith(over, ClaudeSnapshotOptions{AvailableModels: available}, dryRun)
}

// ClaudeSnapshotWith freezes the settings of one Claude process the harness starts, written once to
// state/settings/<sha12>.json. Equal content shares one file and nothing edits it. A dry run computes the path only.
func ClaudeSnapshotWith(over []byte, opts ClaudeSnapshotOptions, dryRun bool) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal(assets.SettingsTemplate(), &doc); err != nil {
		return "", fmt.Errorf("settings template: %w", err)
	}
	launchConditions(doc, opts)
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	if raw, err = mergeMachineFragment(raw); err != nil {
		return "", err
	}
	if over != nil {
		if raw, err = assets.MergeSettings(raw, over); err != nil {
			return "", fmt.Errorf("--settings: %w", err)
		}
	}
	sum := sha256.Sum256(raw)
	path := filepath.Join(paths.StateDir(), "settings", hex.EncodeToString(sum[:6])+".json")
	if dryRun {
		return path, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := fsx.WriteAtomic(path, raw, 0o600); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	return path, nil
}

// ClaudeLayers is every frozen setting before any launch condition: the embedded template with the machine fragment
// over it. Install writes it into the user settings file, so a session the launcher does not start has it too.
func ClaudeLayers() ([]byte, error) { return mergeMachineFragment(assets.SettingsTemplate()) }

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
func launchConditions(doc map[string]any, opts ClaudeSnapshotOptions) {
	if len(opts.AvailableModels) > 0 {
		doc["availableModels"] = opts.AvailableModels
	}
	if opts.DisableRemoteControl {
		doc["remoteControlAtStartup"] = false
	}
}
