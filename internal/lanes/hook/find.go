package hook

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// Find searches repo, common git dir, then user config hooks; a non-executable hit sets warn and continues.
func Find(repoRoot, commonGitDir string, event Event) (path string, ok bool, warn string) {
	for _, dir := range hookDirs(repoRoot, commonGitDir) {
		p := filepath.Join(dir, string(event))
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if runtime.GOOS != "windows" && st.Mode().Perm()&0o111 == 0 {
			warn = "hook " + p + " is not executable"
			continue
		}
		return p, true, warn
	}
	return "", false, warn
}

func hookDirs(repoRoot, commonGitDir string) []string {
	var dirs []string
	if repoRoot != "" {
		dirs = append(dirs, filepath.Join(repoRoot, ".lanes", "hooks"))
	}
	if commonGitDir != "" {
		dirs = append(dirs, filepath.Join(commonGitDir, "lanes", "hooks"))
	}
	return append(dirs, filepath.Join(userConfigHome(), "lanes", "hooks"))
}

func userConfigHome() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return x
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config")
	}
	return paths.ConfigDir()
}
