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

// ClaudeSnapshot freezes a headless leaf's settings: template with launchConditions, machine fragment, then over.
func ClaudeSnapshot(over []byte, dryRun bool) (string, error) {
	return ClaudeSnapshotWith(over, ClaudeSnapshotOptions{DisableRemoteControl: true}, dryRun)
}

// ClaudeSnapshotModels is ClaudeSnapshotWith with the model picker limited to available; none is unlimited.
func ClaudeSnapshotModels(over []byte, available []string, dryRun bool) (string, error) {
	return ClaudeSnapshotWith(over, ClaudeSnapshotOptions{AvailableModels: available}, dryRun)
}

// ClaudeSnapshotWith writes one Claude process's settings once to state/settings/<sha12>.json; dryRun only names it.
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

// ClaudeLayers is the embedded template with the machine fragment over it, before any launch condition.
func ClaudeLayers() ([]byte, error) { return mergeMachineFragment(assets.SettingsTemplate()) }

// machineFragment is the state-dir file of machine-only settings merged into every snapshot.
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
