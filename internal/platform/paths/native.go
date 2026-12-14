package paths

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ShimExec starts the line every shim `claude-code install` writes re-enters the launcher with (`exec "$cc" <verb>`).
const ShimExec = `exec "$cc" `

// shimMaxBytes is larger than any shim install writes; vendor binaries at the same paths run to hundreds of MB.
const shimMaxBytes = 4096

// NativeBinary finds name on PATH as its vendor installed it, or "" when none is there. It skips <config dir>/bin,
// each of skipDirs, links resolving into those directories and every harness shim, so a shim in one directory never
// names a shim in another as the native binary (that loop execs the launcher forever).
func NativeBinary(name string, skipDirs ...string) string {
	skip := map[string]bool{filepath.Join(ConfigDir(), "bin"): true}
	for _, d := range skipDirs {
		if d != "" {
			skip[filepath.Clean(d)] = true
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) || skip[filepath.Clean(dir)] {
			continue
		}
		p, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err == nil && (skip[filepath.Dir(real)] || isResolvedShim(real)) {
			continue
		}
		return p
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
	data, err := os.ReadFile(real)
	return err == nil && IsShimScript(data)
}

// IsShimScript reports whether data is a `#!/bin/sh` script that execs `"$cc" <verb>`; vendor scripts have no `$cc`.
func IsShimScript(data []byte) bool {
	s := string(data)
	return strings.HasPrefix(s, "#!/bin/sh\n") && strings.Contains(s, ShimExec)
}
