package doctor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/proc"
)

type hostToolSpec struct {
	name     string
	required bool
}

var defaultHostTools = []hostToolSpec{
	{name: "git", required: true},
	{name: "rg", required: true},
	{name: "gh", required: true},
	{name: "jq", required: true},
	{name: "rclone", required: false},
	{name: "restic", required: false},
	{name: "sqlite3", required: false},
}

// HostTools reports external CLI availability across PATH and standard prefixes with platform-specific fix hints.
func HostTools() Check {
	return NewCheck("tools", "install", checkHostTools)
}

func checkHostTools(context.Context) []Finding {
	out := make([]Finding, 0, len(defaultHostTools)+1)
	rcloneFound := false
	for _, spec := range defaultHostTools {
		f, found := hostToolFinding(spec.name, spec.required)
		if spec.name == "rclone" {
			rcloneFound = found
		}
		out = append(out, f)
	}
	if runtime.GOOS == "linux" {
		out = append(out, linuxFuseFinding(rcloneFound))
	}
	return out
}

func hostToolFinding(name string, required bool) (Finding, bool) {
	if p, onPath := host.ResolveTool(name); p != "" {
		if onPath {
			return finding(StatusOK, name+": "+p, "", ""), true
		}
		return finding(StatusOK, name+": "+p+" (off PATH)", "", "make setup-env"), true
	}
	st := StatusSkip
	if required {
		st = StatusWarn
	}
	return finding(st, name+": not installed", "", host.FixHint(name)), false
}

func linuxFuseFinding(rcloneFound bool) Finding {
	if p, onPath := host.ResolveTool("fusermount3"); p != "" {
		return foundToolRow("fusermount3", p, onPath)
	}
	if p, onPath := host.ResolveTool("fusermount"); p != "" {
		return foundToolRow("fusermount", p, onPath)
	}
	st := StatusSkip
	if rcloneFound {
		st = StatusWarn
	}
	return finding(st, "fusermount3: not installed", "", host.FixHint("fusermount3"))
}

func foundToolRow(name, path string, onPath bool) Finding {
	if onPath {
		return finding(StatusOK, name+": "+path, "", "")
	}
	return finding(StatusOK, name+": "+path+" (off PATH)", "", "make setup-env")
}

// CodesignCert checks on macOS that claude-code-local exists and signs bin/claude-code for stable BTM identity.
func CodesignCert(binaries []Binary) Check {
	return NewCheck("codesign", "install", func(ctx context.Context) []Finding {
		return []Finding{checkCodesignCert(ctx, binaries)}
	})
}

func checkCodesignCert(ctx context.Context, binaries []Binary) Finding {
	if runtime.GOOS != "darwin" {
		return finding(StatusSkip, "codesign: macOS only", "", "")
	}
	binPath := mainBinaryPath(binaries)
	if binPath == "" {
		return finding(StatusSkip, "codesign: claude-code binary not installed", "", "")
	}
	idRes, err := proc.Run(ctx, proc.Spec{Name: "security", Args: []string{"find-identity", "-p", "codesigning"}})
	idText := string(idRes.Stdout) + string(idRes.Stderr)
	if err != nil || !strings.Contains(idText, `"claude-code-local"`) {
		return finding(StatusWarn, "codesign: claude-code-local identity absent (rebuilds use ad-hoc signatures)",
			"", "make codesign-cert && make install")
	}
	sigRes, _ := proc.Run(ctx, proc.Spec{Name: "codesign", Args: []string{"-dv", "--verbose=2", binPath}})
	sigText := string(sigRes.Stderr) + string(sigRes.Stdout)
	if strings.Contains(sigText, "Authority=claude-code-local") {
		return finding(StatusOK, "codesign: signed with claude-code-local", "", "")
	}
	return finding(StatusWarn, "codesign: binary is ad-hoc signed despite claude-code-local identity", "", "make install")
}

func mainBinaryPath(binaries []Binary) string {
	for _, b := range binaries {
		if filepath.Base(b.Path) != "claude-code" {
			continue
		}
		if _, err := os.Stat(b.Path); err == nil {
			return b.Path
		}
	}
	return ""
}
