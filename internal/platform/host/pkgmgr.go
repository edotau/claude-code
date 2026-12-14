package host

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// PkgMgr names a detected host package manager binary.
type PkgMgr string

const (
	PkgBrew   PkgMgr = "brew"
	PkgPort   PkgMgr = "port"
	PkgApt    PkgMgr = "apt-get"
	PkgDnf    PkgMgr = "dnf"
	PkgPacman PkgMgr = "pacman"
	PkgZypper PkgMgr = "zypper"
	PkgApk    PkgMgr = "apk"
	PkgWinget PkgMgr = "winget"
	PkgScoop  PkgMgr = "scoop"
	PkgChoco  PkgMgr = "choco"
)

const ensureToolTimeout = 45 * time.Second

// DetectPkgMgr probes standard paths and returns the preferred package manager for this host.
func DetectPkgMgr() PkgMgr {
	return DetectPkgMgrWith(runtime.GOOS, ResolveTool)
}

// DetectPkgMgrWith selects the preferred package manager for goos using the supplied lookup function.
func DetectPkgMgrWith(goos string, look func(string) (string, bool)) PkgMgr {
	var order []PkgMgr
	switch goos {
	case "darwin":
		order = []PkgMgr{PkgBrew, PkgPort}
	case "linux":
		// Native system managers precede Linuxbrew so kernel/FUSE tools resolve from the distro.
		order = []PkgMgr{PkgApt, PkgDnf, PkgPacman, PkgZypper, PkgApk, PkgBrew}
	case "windows":
		order = []PkgMgr{PkgWinget, PkgScoop, PkgChoco}
	default:
		order = []PkgMgr{PkgBrew, PkgApt, PkgDnf, PkgPacman, PkgApk}
	}
	for _, pm := range order {
		if p, _ := look(string(pm)); p != "" {
			return pm
		}
	}
	return ""
}

func pkgNameFor(pm PkgMgr, goos, tool string) string {
	switch tool {
	case "rg":
		return "ripgrep"
	case "fd":
		if pm == PkgApt {
			return "fd-find"
		}
		return "fd"
	case "gh":
		if pm == PkgPacman {
			return "github-cli"
		}
		return "gh"
	case "sqlite3":
		if pm == PkgDnf || pm == PkgPacman || pm == PkgApk {
			return "sqlite"
		}
		return "sqlite3"
	case "fusermount3", "fusermount":
		if goos == "darwin" {
			return ""
		}
		return "fuse3"
	case "tsc":
		if pm == PkgBrew {
			return "typescript"
		}
		return ""
	default:
		return tool
	}
}

// FormatInstallHint formats a platform-specific advisory install command for tool under pm and goos.
func FormatInstallHint(pm PkgMgr, goos, tool string) string {
	if tool == "" {
		return ""
	}
	if tool == "databricks" {
		if pm == PkgBrew {
			return "brew tap databricks/tap && brew install databricks"
		}
		if goos == "linux" {
			return "curl -fsSL https://raw.githubusercontent.com/databricks/setup-cli/main/install.sh | sh"
		}
	}
	if tool == "tsc" && pm != PkgBrew {
		return "make toolchain"
	}
	pkg := pkgNameFor(pm, goos, tool)
	if pkg == "" {
		return ""
	}
	return pkgMgrCommand(pm, pkg)
}

func pkgMgrCommand(pm PkgMgr, pkg string) string {
	switch pm {
	case PkgBrew:
		return "brew install " + pkg
	case PkgPort:
		return "sudo port install " + pkg
	case PkgApt:
		return "sudo apt-get install -y " + pkg
	case PkgDnf:
		return "sudo dnf install -y " + pkg
	case PkgPacman:
		return "sudo pacman -S --noconfirm " + pkg
	case PkgZypper:
		return "sudo zypper install -y " + pkg
	case PkgApk:
		return "apk add " + pkg
	case PkgWinget:
		return "winget install " + pkg
	case PkgScoop:
		return "scoop install " + pkg
	case PkgChoco:
		return "choco install -y " + pkg
	default:
		return ""
	}
}

// InstallHint returns the advisory package-manager command for tool on the current host.
func InstallHint(tool string) string {
	return FormatInstallHint(DetectPkgMgr(), runtime.GOOS, tool)
}

// IsDepsManaged reports whether `make deps` can provision tool unprivileged into ~/.local/bin.
func IsDepsManaged(tool string) bool {
	switch tool {
	case "rg", "jq", "gh", "rclone", "restic":
		return true
	default:
		return false
	}
}

// FixHint returns the recommended user-facing fix command, preferring `make deps` when managed.
func FixHint(tool string) string {
	hint := InstallHint(tool)
	if !IsDepsManaged(tool) {
		return hint
	}
	if hint != "" {
		return "make deps (or: " + hint + ")"
	}
	return "make deps"
}

// EnsureTool resolves tool on disk, attempts non-interactive provisioning if missing, or returns a FixHint error.
func EnsureTool(ctx context.Context, configDir, tool string) (string, error) {
	if p, _ := ResolveTool(tool); p != "" {
		return p, nil
	}
	tryAutoInstall(ctx, configDir, tool)
	if p, _ := ResolveTool(tool); p != "" {
		return p, nil
	}
	if fix := FixHint(tool); fix != "" {
		return "", fmt.Errorf("%s not found; run: %s", tool, fix)
	}
	return "", fmt.Errorf("%s not found on PATH", tool)
}

func tryAutoInstall(ctx context.Context, configDir, tool string) {
	child, cancel := context.WithTimeout(ctx, ensureToolTimeout)
	defer cancel()
	if tryBrewInstall(child, tool) {
		return
	}
	if tryNativeInstall(child, tool) {
		return
	}
	tryMakeDepsInstall(child, configDir, tool)
}

func tryBrewInstall(ctx context.Context, tool string) bool {
	if tool == "databricks" || os.Geteuid() == 0 {
		return false
	}
	brewBin, _ := ResolveTool("brew")
	pkg := pkgNameFor(PkgBrew, runtime.GOOS, tool)
	if brewBin == "" || pkg == "" {
		return false
	}
	cmd := exec.CommandContext(ctx, brewBin, "install", pkg)
	cmd.Env = append(os.Environ(), "HOMEBREW_NO_AUTO_UPDATE=1")
	cmd.WaitDelay = time.Second
	return cmd.Run() == nil
}

func tryNativeInstall(ctx context.Context, tool string) bool {
	if !nonInteractiveRoot(ctx) {
		return false
	}
	pm := DetectPkgMgr()
	pkg := pkgNameFor(pm, runtime.GOOS, tool)
	args := nativeInstallArgs(pm, pkg)
	if len(args) == 0 {
		return false
	}
	bin := args[0]
	rest := args[1:]
	if os.Geteuid() != 0 {
		rest = append([]string{"-n", bin}, rest...)
		bin = "sudo"
	}
	cmd := exec.CommandContext(ctx, bin, rest...)
	if pm == PkgApt {
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	}
	cmd.WaitDelay = time.Second
	return cmd.Run() == nil
}

func nativeInstallArgs(pm PkgMgr, pkg string) []string {
	if pkg == "" {
		return nil
	}
	switch pm {
	case PkgApt:
		return []string{"apt-get", "install", "-y", pkg}
	case PkgDnf:
		return []string{"dnf", "install", "-y", pkg}
	case PkgPacman:
		return []string{"pacman", "-S", "--noconfirm", pkg}
	case PkgZypper:
		return []string{"zypper", "install", "-y", pkg}
	case PkgApk:
		return []string{"apk", "add", pkg}
	default:
		return nil
	}
}

func nonInteractiveRoot(ctx context.Context) bool {
	if os.Geteuid() == 0 {
		return true
	}
	sudoBin, _ := ResolveTool("sudo")
	if sudoBin == "" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, sudoBin, "-n", "true")
	cmd.WaitDelay = time.Second
	return cmd.Run() == nil
}

func tryMakeDepsInstall(ctx context.Context, configDir, tool string) {
	if !IsDepsManaged(tool) || configDir == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(configDir, "Makefile")); err != nil {
		return
	}
	makeBin, _ := ResolveTool("make")
	if makeBin == "" {
		return
	}
	cmd := exec.CommandContext(ctx, makeBin, "-C", configDir, "--no-print-directory", "deps", "TOOLS="+tool)
	cmd.WaitDelay = time.Second
	_ = cmd.Run()
}
