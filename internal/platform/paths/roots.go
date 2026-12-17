package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
)

// BuildStamp is the revision the binary was built from, "-dirty" for a modified tree, "" when go recorded none.
var BuildStamp = vcsStamp()

// vcsStamp reads what go build embeds, so every build recipe yields the same bytes and needs no -X flag.
func vcsStamp() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	return rev + dirty
}

// configCache maps an absolute config dir to its resolved form; only a resolved path is kept.
var configCache sync.Map

// ConfigDir resolves existing symlinks but does not require configuration to have been created yet.
func ConfigDir() string {
	dir := ClaudeDir()
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if hit, ok := configCache.Load(absolute); ok {
		return hit.(string)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return absolute
	}
	configCache.Store(absolute, resolved)
	return resolved
}

func StateDir() string {
	return filepath.Join(ConfigDir(), "state")
}

// VaultPath is the rebuild's vault; the legacy harness keeps state/vault.db (schema 8), which this layout cannot read.
func VaultPath() string {
	return filepath.Join(StateDir(), "vault-v1.db")
}

// CABundle is the machine's CA bundle (system roots plus corporate CAs); it lives in state, never in the repo.
func CABundle() string {
	return filepath.Join(StateDir(), "certs", "corp-ca-bundle.pem")
}

// ErrNoRepo says a directory lies outside every git repository.
var ErrNoRepo = errors.New("no git repository")

// RepoRoot is the nearest directory at or above cwd that holds a git marker.
func RepoRoot(cwd string) (string, error) {
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
	}
	dir, err := canonicalDirectory(cwd)
	if err != nil {
		return "", err
	}
	for {
		found, err := hasGitMarker(dir)
		if err != nil {
			return "", err
		}
		if found {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("%w above %q", ErrNoRepo, cwd)
		}
		dir = parent
	}
}

// RepoRootOrDir is the git root above dir; outside a repository it is dir made absolute, else the working directory.
func RepoRootOrDir(dir string) string {
	if root, err := RepoRoot(dir); err == nil {
		return root
	}
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
		return dir
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "."
}

func hasGitMarker(dir string) (bool, error) {
	entry, err := os.Stat(filepath.Join(dir, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect git marker in %q: %w", dir, err)
	}
	return entry.IsDir() || entry.Mode().IsRegular(), nil
}

func GitCommonDir(repoRoot string) (string, error) {
	gitDir, err := checkoutGitDir(repoRoot)
	if err != nil {
		return "", err
	}
	commonFile := filepath.Join(gitDir, "commondir")
	data, err := os.ReadFile(commonFile)
	if errors.Is(err, os.ErrNotExist) {
		return gitDir, nil
	}
	if err != nil {
		return "", fmt.Errorf("read %q: %w", commonFile, err)
	}
	common := strings.TrimSpace(string(data))
	if common == "" {
		return "", fmt.Errorf("empty git common directory in %q", commonFile)
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return canonicalDirectory(common)
}

func checkoutGitDir(repoRoot string) (string, error) {
	root, err := canonicalDirectory(repoRoot)
	if err != nil {
		return "", err
	}
	gitDir := filepath.Join(root, ".git")
	info, lerr := os.Lstat(gitDir)
	if lerr == nil && info.IsDir() {
		return gitDir, nil
	}
	if info, err = os.Stat(gitDir); err != nil {
		return "", fmt.Errorf("inspect %q: %w", gitDir, err)
	}
	if info.IsDir() {
		return canonicalDirectory(gitDir)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("git marker is not a directory or regular file: %q", gitDir)
	}
	data, err := os.ReadFile(gitDir)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", gitDir, err)
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return "", fmt.Errorf("invalid gitdir directive in %q", gitDir)
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(root, value)
	}
	return canonicalDirectory(value)
}

func canonicalDirectory(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("absolute directory %q: %w", dir, err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", dir, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect directory %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %q", resolved)
	}
	return resolved, nil
}

// PluginDirsEnv is the variable the host reads for plugin folders to load at session start.
const PluginDirsEnv = "CLAUDE_CODE_PLUGIN_DIRS"

// ModsOffered reports that the environment lists <config dir>/mods as a plugin folder, as the bin/claude shim sets it.
func ModsOffered(configDir string) bool {
	want := filepath.Join(configDir, "mods")
	for p := range strings.SplitSeq(os.Getenv(PluginDirsEnv), string(os.PathListSeparator)) {
		if p != "" && filepath.Clean(p) == want {
			return true
		}
	}
	return false
}
