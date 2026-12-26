package paths

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ShimExec starts the line every shim `claude-code install` writes re-enters the launcher with (`exec "$cc" <verb>`).
const ShimExec = `exec "$cc" `

// shimMaxBytes is larger than any shim install writes; vendor binaries at the same paths run to hundreds of MB.
const shimMaxBytes = 4096

// miseShims is where mise puts its tools; a shell without mise's activation, such as ssh, has it nowhere on PATH.
func miseShims() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "mise", "shims")
}

// NativeBinary finds the vendor's own name on PATH, then in mise, skipping <config dir>/bin, skipDirs and harness shims.
func NativeBinary(name string, skipDirs ...string) string {
	binDir := filepath.Join(ConfigDir(), "bin")
	skip := map[string]bool{binDir: true}
	for _, d := range skipDirs {
		if d != "" {
			skip[filepath.Clean(d)] = true
		}
	}
	shims := []string{filepath.Join(binDir, name)}
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), miseShims()) {
		if !filepath.IsAbs(dir) || skip[filepath.Clean(dir)] {
			continue
		}
		p, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			if isResolvedShim(real) {
				shims = append(shims, p)
				continue
			}
			if skip[filepath.Dir(real)] {
				continue
			}
		}
		return p
	}
	return shimNative(name, shims, skip)
}

// shimHops bounds how many shims shimNative follows from one start, so shims naming each other end.
const shimHops = 4

// shimNative follows the `# native <name> is <path>.` line each shim carries to a binary that is no shim, or "".
func shimNative(name string, shims []string, skip map[string]bool) string {
	for _, p := range shims {
		for range shimHops {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				break
			}
			if !isResolvedShim(real) {
				if _, err := exec.LookPath(real); err == nil && !skip[filepath.Dir(real)] {
					return p
				}
				break
			}
			if p = shimTarget(real, name); p == "" {
				break
			}
		}
	}
	return ""
}

// shimTarget reads the native path from the shim at real, or "" when its header names none.
func shimTarget(real, name string) string {
	data, err := os.ReadFile(real)
	if err != nil {
		return ""
	}
	head := "# native " + name + " is "
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), head); ok {
			return strings.TrimSuffix(rest, ".")
		}
	}
	return ""
}

// IsHarnessShim reports whether path, after links, is a small POSIX script that re-enters `claude-code`.
func IsHarnessShim(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	return err == nil && isResolvedShim(real)
}

func isResolvedShim(real string) bool {
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Size() > shimMaxBytes {
		return false
	}
	f, err := os.Open(real)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var arr [shimMaxBytes]byte
	buf := arr[:info.Size()]
	for n := 0; n < len(buf); {
		m, err := f.Read(buf[n:])
		if err != nil {
			return false
		}
		n += m
	}
	return IsShimScript(buf)
}

// IsShimScript reports whether data is a `#!/bin/sh` script that execs `"$cc" <verb>`; vendor scripts have no `$cc`.
func IsShimScript(data []byte) bool {
	return bytes.HasPrefix(data, []byte("#!/bin/sh\n")) && bytes.Contains(data, []byte(ShimExec))
}
