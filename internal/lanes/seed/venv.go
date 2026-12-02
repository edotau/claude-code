package seed

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// envPythonRe matches a `#!/usr/bin/env python[3[.x]]` shebang line.
var envPythonRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^#!\s*/usr/bin/env\s+(-S\s+)?python(?:3(?:\.[0-9]+)?)?(\s|$)`)
})

// FixVenv rewrites VIRTUAL_ENV, shebangs in bin/*, and pyvenv.cfg from srcRoot to dstRoot.
func FixVenv(srcRoot, dstRoot, relVenv string) error {
	absSrc, err := filepath.Abs(srcRoot)
	if err != nil {
		return err
	}
	absDst, err := filepath.Abs(dstRoot)
	if err != nil {
		return err
	}
	srcVenv := filepath.Join(absSrc, relVenv)
	dstVenv := filepath.Join(absDst, relVenv)
	rep := buildVenvReplacer(absSrc, absDst, srcVenv, dstVenv)
	if err := fixBinDir(dstVenv, rep); err != nil {
		return err
	}
	return fixPyvenvCfg(dstVenv, rep)
}

// buildVenvReplacer maps raw and symlink-resolved source venv and root paths to dstRoot.
func buildVenvReplacer(absSrc, absDst, srcVenv, dstVenv string) *strings.Replacer {
	var pairs []string
	addPair := func(from, to string) {
		if from != "" && from != to {
			pairs = append(pairs, from, to)
		}
	}
	addPair(srcVenv, dstVenv)
	if realVenv, err := filepath.EvalSymlinks(srcVenv); err == nil {
		addPair(realVenv, dstVenv)
	}
	addPair(absSrc, absDst)
	if realSrc, err := filepath.EvalSymlinks(absSrc); err == nil {
		addPair(realSrc, absDst)
	}
	return strings.NewReplacer(pairs...)
}

// fixBinDir rewrites text files in <dstVenv>/bin that reference the source root.
func fixBinDir(dstVenv string, rep *strings.Replacer) error {
	binDir := filepath.Join(dstVenv, "bin")
	entries, err := os.ReadDir(binDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	lanePy := filepath.Join(binDir, "python")
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if err := fixBinFile(filepath.Join(binDir, entry.Name()), lanePy, rep); err != nil {
			return err
		}
	}
	return nil
}

// fixBinFile updates shebangs and VIRTUAL_ENV paths in a single venv bin file if it is text.
func fixBinFile(path, lanePy string, rep *strings.Replacer) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil || isBinaryData(data) {
		return err
	}
	updated := rep.Replace(string(data))
	if strings.HasPrefix(updated, "#!") {
		updated = rewriteEnvShebang(updated, lanePy)
	}
	if updated == string(data) {
		return nil
	}
	return os.WriteFile(path, []byte(updated), info.Mode().Perm())
}

// rewriteEnvShebang rewrites a `#!/usr/bin/env python` header to point directly at lanePy.
func rewriteEnvShebang(content, lanePy string) string {
	m := envPythonRe().FindStringSubmatchIndex(content)
	if m == nil || strings.ContainsAny(lanePy, " \t$\"'\\`") {
		return content
	}
	prefix := "#!"
	if m[2] >= 0 {
		prefix = "#!/usr/bin/env -S "
	}
	return prefix + lanePy + content[m[4]:]
}

// fixPyvenvCfg updates paths in <dstVenv>/pyvenv.cfg that point at the source worktree.
func fixPyvenvCfg(dstVenv string, rep *strings.Replacer) error {
	cfgPath := filepath.Join(dstVenv, "pyvenv.cfg")
	info, err := os.Lstat(cfgPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	updated := rep.Replace(string(data))
	if updated == string(data) {
		return nil
	}
	return os.WriteFile(cfgPath, []byte(updated), info.Mode().Perm())
}

// isBinaryData reports whether data contains a NUL byte in its first 512 bytes.
func isBinaryData(data []byte) bool {
	probe := data
	if len(probe) > 512 {
		probe = probe[:512]
	}
	return bytes.IndexByte(probe, 0) >= 0
}
