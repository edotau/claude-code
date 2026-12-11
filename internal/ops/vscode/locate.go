// Package vscode plans reversible settings updates without coupling editor configuration to agent drivers.
package vscode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

type Edition string

const (
	Stable         Edition = "stable"
	Insiders       Edition = "insiders"
	Antigravity    Edition = "antigravity"
	Remote         Edition = "remote"
	RemoteInsiders Edition = "remote-insiders"
)

// Locations accepts resolved roots so callers need not change process environment to select another user.
type Locations struct {
	OS     string
	Home   string
	Config string // Linux XDG_CONFIG_HOME or Windows APPDATA; empty uses the conventional home-relative root.
}

type Location struct {
	Edition      Edition
	Directory    string
	SettingsPath string
	Exists       bool
}

func Locate(options Locations) ([]Location, error) {
	if options.OS == "" {
		options.OS = runtime.GOOS
	}
	if options.Home == "" {
		return nil, errors.New("vscode: home directory is required")
	}
	root, err := desktopRoot(options)
	if err != nil {
		return nil, err
	}
	out := []Location{
		{Edition: Stable, Directory: filepath.Join(root, "Code", "User")},
		{Edition: Insiders, Directory: filepath.Join(root, "Code - Insiders", "User")},
		{Edition: Antigravity, Directory: filepath.Join(root, "Antigravity IDE", "User")},
		{Edition: Remote, Directory: filepath.Join(options.Home, ".vscode-server", "data", "Machine")},
		{Edition: RemoteInsiders, Directory: filepath.Join(options.Home, ".vscode-server-insiders", "data", "Machine")},
	}
	for i := range out {
		out[i].SettingsPath = filepath.Join(out[i].Directory, "settings.json")
		info, err := os.Stat(out[i].Directory)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("vscode: locate: %w", err)
		}
		out[i].Exists = err == nil && info.IsDir()
	}
	return out, nil
}

func desktopRoot(options Locations) (string, error) {
	switch options.OS {
	case "darwin":
		return filepath.Join(options.Home, "Library", "Application Support"), nil
	case "linux":
		if options.Config != "" {
			return options.Config, nil
		}
		return filepath.Join(options.Home, ".config"), nil
	case "windows":
		if options.Config != "" {
			return options.Config, nil
		}
		return filepath.Join(options.Home, "AppData", "Roaming"), nil
	default:
		return "", fmt.Errorf("vscode: unsupported OS %q", options.OS)
	}
}
