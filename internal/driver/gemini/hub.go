package gemini

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// NativeBinary is the agy that runs as Antigravity ships it: the auto-managed hub binary ~/.gemini/bin/agy, unless
// PATH holds a native agy outside home (a system install wins over the per-user hub).
func NativeBinary(home string, skipDirs ...string) string {
	found := paths.NativeBinary("agy", skipDirs...)
	if home == "" {
		return found
	}
	hub := filepath.Join(home, ".gemini", "bin", "agy")
	if info, err := os.Stat(hub); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 &&
		(found == "" || underDir(home, found)) {
		return hub
	}
	return found
}

func underDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
