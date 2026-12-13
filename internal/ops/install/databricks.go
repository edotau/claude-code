package install

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const databricksInstallTag = "Written by claude-code install"

// FindNativeDatabricks resolves the vendor databricks CLI on PATH or standard install prefixes, skipping harness shims.
func FindNativeDatabricks(home, shimDir string) string {
	cleanShim, claudeBin := cleanOptionalDir(shimDir), ""
	if home != "" {
		claudeBin = filepath.Clean(filepath.Join(home, ".claude", "bin"))
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p := filepath.Join(filepath.Clean(dir), "databricks"); isNativeDatabricks(p, cleanShim, claudeBin) {
			return p
		}
	}
	fallbacks := []string{"/opt/homebrew/bin/databricks", "/usr/local/bin/databricks"}
	if home != "" {
		fallbacks = append(fallbacks, filepath.Join(home, ".local", "bin", "databricks"))
	}
	for _, p := range fallbacks {
		if isNativeDatabricks(p, cleanShim, claudeBin) {
			return p
		}
	}
	return ""
}

// RenderDatabricksShim builds the POSIX bin/databricks launcher shim with telemetry opt-out and fast passthroughs.
func RenderDatabricksShim(claudeCodeBin, nativeDatabricksBin string) []byte {
	cc := shDoubleQuote(claudeCodeBin)
	native := shDoubleQuote(nativeDatabricksBin)
	script := fmt.Sprintf(shimMarker+" (edits are overwritten); native databricks is %s.\n"+
		"export DATABRICKS_CLI_DISABLE_TELEMETRY=\"${DATABRICKS_CLI_DISABLE_TELEMETRY:-1}\"\n"+
		"cc=%s\n"+
		"case \"${1:-}\" in\n"+
		"  version|--version|-v|help|--help|-h|completion|auth)\n"+
		"    exec %s \"$@\"\n"+
		"    ;;\n"+
		"esac\n"+
		"if [ -n \"${DATABRICKS_HOST:-}\" ] && [ -n \"${DATABRICKS_TOKEN:-}\" ]; then\n"+
		"  exec %s \"$@\"\n"+
		"fi\n"+
		"if [ ! -x \"$cc\" ]; then\n"+
		"  exec %s \"$@\"\n"+
		"fi\n"+
		"exec \"$cc\" databricks env --exec --native %s -- \"$@\"\n",
		nativeDatabricksBin, cc, native, native, native, native)
	return []byte(script)
}

func syncGlobalShims(o Options, home, binDir, bin string, dryRun bool) []Step {
	var steps []Step
	if s := syncDatabricksShim(o, home, binDir, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	if s := SyncDesktopShim(o, binDir, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	steps = append(steps, syncLocalHarnessLinks(home, binDir, dryRun)...)
	return steps
}

// RenderDesktopShim returns the POSIX shell wrapper delegating `desktop` to `claude-code desktop`.
func RenderDesktopShim(claudeCodeBin string) []byte {
	script := fmt.Sprintf("%s unified desktop UI launcher.\n"+
		"cc=%s\n"+
		"if [ ! -x \"$cc\" ]; then\n"+
		"  echo \"desktop: $cc is missing\" >&2\n"+
		"  exit 1\n"+
		"fi\n"+
		"exec \"$cc\" desktop \"$@\"\n",
		shimMarker, shDoubleQuote(claudeCodeBin))
	return []byte(script)
}

// SyncDesktopShim writes <binDir>/desktop unless a compiled non-harness binary already lives there.
func SyncDesktopShim(o Options, binDir, bin string, dryRun bool) *Step {
	if binDir == "" || bin == "" {
		return nil
	}
	target := filepath.Join(filepath.Clean(binDir), "desktop")
	if info, err := os.Lstat(target); err == nil && (info.IsDir() || isCompiledBinary(target)) {
		st := Kept
		if dryRun {
			st = Keep
		}
		return &Step{Name: "desktop-shim", Path: target, Status: st, Reason: "native desktop binary kept"}
	}
	step := Step{Name: "desktop-shim", Path: target, Reason: "desktop -> " + bin + " desktop"}
	want := RenderDesktopShim(bin)
	prev, foreign, err := readShim(step.Path)
	if err != nil && !os.IsNotExist(err) {
		step.Status, step.Reason = Failed, err.Error()
		return &step
	}
	switch {
	case err == nil && !foreign && bytes.Equal(prev, want):
		step.Status = Unchanged
		return &step
	case foreign:
		step.Reason += "; existing desktop moves to " + shimBackupDir(o)
	}
	step.Status = Replace
	if os.IsNotExist(err) {
		step.Status = Install
	}
	if dryRun {
		return &step
	}
	return writeLauncherShim(o, step, want, foreign)
}

// syncDatabricksShim writes <binDir>/databricks unless no vendor CLI exists or target is a compiled vendor binary.
func syncDatabricksShim(o Options, home, binDir, bin string, dryRun bool) *Step {
	if binDir == "" {
		return nil
	}
	cleanBin := filepath.Clean(binDir)
	if cleanBin != filepath.Join(home, ".claude", "bin") {
		if _, err := os.Stat(filepath.Join(cleanBin, "claude")); err != nil {
			return nil
		}
	}
	target := filepath.Join(cleanBin, "databricks")
	if info, err := os.Lstat(target); err == nil && (info.IsDir() || isCompiledBinary(target)) {
		st := Kept
		if dryRun {
			st = Keep
		}
		return &Step{Name: "databricks-shim", Path: target, Status: st, Reason: "native databricks binary kept"}
	}
	native := FindNativeDatabricks(home, cleanBin)
	if native == "" {
		return nil
	}
	step := Step{Name: "databricks-shim", Path: target, Reason: "native databricks -> " + native}
	want := RenderDatabricksShim(bin, native)
	prev, foreign, err := readShim(step.Path)
	if err != nil && !os.IsNotExist(err) {
		step.Status, step.Reason = Failed, err.Error()
		return &step
	}
	switch {
	case err == nil && !foreign && bytes.Equal(prev, want):
		step.Status = Unchanged
		return &step
	case foreign:
		step.Reason += "; the databricks found there moves to " + shimBackupDir(o)
	}
	step.Status = Replace
	if os.IsNotExist(err) {
		step.Status = Install
	}
	if dryRun {
		return &step
	}
	return writeLauncherShim(o, step, want, foreign)
}

func cleanOptionalDir(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func isSkippedShimDir(dir, cleanShim, claudeBin string) bool {
	clean := filepath.Clean(dir)
	return (cleanShim != "" && clean == cleanShim) || (claudeBin != "" && clean == claudeBin)
}

func isNativeDatabricks(path, cleanShim, claudeBin string) bool {
	if !filepath.IsAbs(path) || isSkippedShimDir(filepath.Dir(path), cleanShim, claudeBin) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && isSkippedShimDir(filepath.Dir(real), cleanShim, claudeBin) {
		return false
	}
	return !fileHeadContains(path, databricksInstallTag)
}

func fileHeadContains(path, needle string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var buf [4096]byte
	n, _ := io.ReadFull(f, buf[:])
	return n > 0 && bytes.Contains(buf[:n], []byte(needle))
}

// isCompiledBinary checks ELF, Mach-O (32/64/universal), and PE headers so a real vendor binary is never replaced.
func isCompiledBinary(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var magic [4]byte
	n, _ := io.ReadFull(f, magic[:])
	if n >= 2 && magic[0] == 'M' && magic[1] == 'Z' {
		return true
	}
	if n < 4 {
		return false
	}
	switch magic {
	case [4]byte{0x7f, 'E', 'L', 'F'},
		[4]byte{0xfe, 0xed, 0xfa, 0xce}, [4]byte{0xce, 0xfa, 0xed, 0xfe},
		[4]byte{0xfe, 0xed, 0xfa, 0xcf}, [4]byte{0xcf, 0xfa, 0xed, 0xfe},
		[4]byte{0xca, 0xfe, 0xba, 0xbe}, [4]byte{0xbe, 0xba, 0xfe, 0xca},
		[4]byte{0xca, 0xfe, 0xba, 0xbf}, [4]byte{0xbf, 0xba, 0xfe, 0xca}:
		return true
	}
	return false
}

func shDoubleQuote(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")
	return `"` + replacer.Replace(s) + `"`
}
