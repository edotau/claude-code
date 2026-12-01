package plans

import (
	"path/filepath"
	"slices"
	"strings"
)

// UnitFile names the unit file of task id beside owned file own: <dir>/<file>_<task>.<ext>.
func UnitFile(own, id string) string {
	own = strings.TrimRight(own, "/")
	ext := filepath.Ext(own)
	if ext == filepath.Base(own) {
		ext = ""
	}
	id = strings.TrimSpace(id)
	if len(id) >= 6 && strings.EqualFold(id[:6], "phase ") {
		id = id[6:]
	}
	task := strings.ToLower(strings.NewReplacer(" ", "", ".", "_").Replace(id))
	stem := strings.TrimSuffix(own, ext)
	if !goSourceExts[ext] {
		return stem + "_" + task + ext
	}
	if tail := task[strings.LastIndex(task, "_")+1:]; tail == "test" || slices.Contains(goArchList, tail) || slices.Contains(goOSList, tail) {
		task += "_id" // a trailing 386, linux or test in the task would constrain the file
	}
	stem, suffix := cutGoSuffixes(stem)
	return stem + "_" + task + suffix + ext
}

// cutGoSuffixes splits the _GOOS, _GOARCH and _test filename constraints off stem.
func cutGoSuffixes(stem string) (string, string) {
	suffix := ""
	if s, ok := strings.CutSuffix(stem, "_test"); ok {
		stem, suffix = s, "_test"
	}
	for _, arch := range goArchList {
		if s, ok := strings.CutSuffix(stem, "_"+arch); ok {
			stem, suffix = s, "_"+arch+suffix
			break
		}
	}
	if p, ok := cutGoOS(stem); ok {
		stem, suffix = p.stem, "_"+p.goos+suffix
	}
	return stem, suffix
}

var (
	goSourceExts = map[string]bool{".go": true, ".s": true, ".S": true, ".sx": true, ".c": true, ".cc": true, ".cpp": true,
		".cxx": true, ".h": true, ".hh": true, ".hpp": true, ".hxx": true, ".m": true, ".f": true, ".F": true, ".for": true,
		".f90": true, ".swig": true, ".swigcxx": true, ".syso": true}
	goOSList   = []string{"aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "js", "linux", "nacl", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows", "zos"}
	goArchList = []string{"386", "amd64", "amd64p32", "arm", "arm64", "arm64be", "armbe", "loong64", "mips", "mips64", "mips64le", "mips64p32", "mips64p32le", "mipsle", "ppc", "ppc64", "ppc64le", "riscv", "riscv64", "s390", "s390x", "sparc", "sparc64", "wasm"}
)

type goOSCut struct{ stem, goos string }

// cutGoOS splits a trailing _GOOS off stem.
func cutGoOS(stem string) (goOSCut, bool) {
	for _, goos := range goOSList {
		if s, ok := strings.CutSuffix(stem, "_"+goos); ok {
			return goOSCut{s, goos}, true
		}
	}
	return goOSCut{}, false
}
