// Package desktop edits only caller-owned MCP entries while preserving the rest of Claude Desktop's config.
package desktop

import (
	"errors"
	"os"
	"path/filepath"
)

type Location struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

// Locate uses the OS config directory; an explicit support directory keeps discovery usable in isolated callers.
func Locate(supportDirectory ...string) (Location, error) {
	if len(supportDirectory) > 1 {
		return Location{}, errors.New("desktop: expected at most one support directory")
	}
	var dir string
	if len(supportDirectory) == 1 {
		dir = supportDirectory[0]
	}
	if dir == "" {
		root, err := os.UserConfigDir()
		if err != nil {
			return Location{}, err
		}
		dir = filepath.Join(root, "Claude")
	}
	path, err := filepath.Abs(filepath.Join(dir, "claude_desktop_config.json"))
	if err != nil {
		return Location{}, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Location{Path: path}, nil
	}
	if err != nil {
		return Location{}, err
	}
	if !info.Mode().IsRegular() {
		return Location{}, errors.New("desktop: config is not a regular file")
	}
	return Location{Path: path, Exists: true}, nil
}
