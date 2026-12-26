package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const macTailscaleCLI = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// StandardBinDirs returns ordered, deduplicated bin directories for the current OS and user home.
func StandardBinDirs(home string) []string {
	return standardBinDirsFor(runtime.GOOS, home)
}

func standardBinDirsFor(goos, home string) []string {
	var raw []string
	if home != "" {
		raw = append(raw,
			filepath.Join(home, ".claude", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "go", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".nix-profile", "bin"),
		)
	}
	switch goos {
	case "darwin":
		raw = append(raw, "/opt/homebrew/bin", "/opt/homebrew/sbin", "/opt/local/bin")
	case "linux":
		raw = append(raw, "/home/linuxbrew/.linuxbrew/bin")
		if home != "" {
			raw = append(raw, filepath.Join(home, ".linuxbrew", "bin"))
		}
		raw = append(raw, "/snap/bin")
	}
	raw = append(raw,
		"/nix/var/nix/profiles/default/bin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	)
	return dedupeDirs(raw)
}

func dedupeDirs(dirs []string) []string {
	seen := make(map[string]bool, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		clean := filepath.Clean(d)
		if clean == "" || clean == "." || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}

// ServicePath joins StandardBinDirs into a PATH value suitable for launchd and systemd user services.
func ServicePath(home string) string {
	return strings.Join(StandardBinDirs(home), string(os.PathListSeparator))
}

// ToolEnv is this process's environment with StandardBinDirs after PATH, so a script tool finds its interpreter.
func ToolEnv(home string) []string {
	path := ServicePath(home)
	if cur := os.Getenv("PATH"); cur != "" {
		path = cur + string(os.PathListSeparator) + path
	}
	return append(os.Environ(), "PATH="+path)
}

// ResolveTool finds an executable on PATH or in standard OS/user bin directories.
func ResolveTool(name string) (path string, onPath bool) {
	home, _ := os.UserHomeDir()
	return ResolveToolIn(home, "", name)
}

// ResolveToolIn finds an executable on PATH, in workDir-local toolchains, or in standard OS/user bin directories.
func ResolveToolIn(home, workDir, name string) (path string, onPath bool) {
	if strings.TrimSpace(name) == "" {
		return "", false
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	for _, cand := range toolCandidates(runtime.GOOS, home, workDir, name) {
		if isExecutableFile(cand) {
			return cand, false
		}
	}
	return "", false
}

func toolCandidates(goos, home, workDir, name string) []string {
	var cands []string
	if workDir != "" {
		cands = append(cands,
			filepath.Join(workDir, "node_modules", ".bin", name),
			filepath.Join(workDir, ".venv", "bin", name),
		)
	}
	for _, dir := range standardBinDirsFor(goos, home) {
		cands = append(cands, filepath.Join(dir, name))
	}
	if goos == "darwin" && name == "tailscale" {
		cands = append(cands, macTailscaleCLI)
	}
	return cands
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}
