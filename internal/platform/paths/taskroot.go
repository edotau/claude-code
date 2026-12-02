package paths

import (
	"os"
	"runtime"
)

// TaskRoot is the dir holding Claude Code's claude-<uid> task output; macOS uses /private/tmp, not $TMPDIR.
func TaskRoot() string {
	if runtime.GOOS == "darwin" {
		return "/private/tmp"
	}
	return os.TempDir()
}
