package worktree

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

func docsScopeGate(files []string) string {
	var gate strings.Builder
	gate.WriteString("claude-code agents diff --check --gates docs --base " + lintBase)
	for _, f := range files {
		gate.WriteString(" --path ")
		gate.WriteString(textutil.ShellQuote(f))
	}
	return gate.String()
}

func hasRootSuffix(dir string, suffixes ...string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		for _, s := range suffixes {
			if strings.HasSuffix(e.Name(), s) {
				return true
			}
		}
	}
	return false
}

// dirOf is the directory of file t; a leading - keeps its ./ so the runner never reads it as an option.
func dirOf(t string) string {
	if d := path.Dir(t); strings.HasPrefix(d, "-") {
		return "./" + d
	}
	return path.Dir(t)
}

// pythonTargetGate runs test files directly; any other file runs the pytest gate for its directory.
func pythonTargetGate(dir string, targets []string) string {
	var out []string
	for _, t := range targets {
		base := filepath.Base(t)
		direct := strings.HasSuffix(base, ".py") && (strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py"))
		if isFile(filepath.Join(dir, t)) && !direct {
			t = dirOf(t)
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return pythonScopeGate(dir, out)
}

// npmTargetGate maps existing files to their directory and runs the npm test script on them.
func npmTargetGate(dir string, targets []string) string {
	var out []string
	for _, t := range targets {
		if isFile(filepath.Join(dir, t)) {
			t = dirOf(t)
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return npmScopeGate(out)
}

// cargoTargetGate: cargo test filters by test name, not directory, so a scoped run is refused as before.
func cargoTargetGate(_ string, targets []string) string {
	if len(targets) > 0 {
		return ""
	}
	return "cargo build && cargo test"
}

// noteFull prefixes gate with a one-line stderr note that the full test command runs instead of a narrowed one.
func noteFull(why, gate string) string {
	return "echo " + textutil.ShellQuote("verify: "+why+"; running the full test command") + " >&2 && " + gate
}

// fixedFullGate: no known-correct narrowed form (an empty filter fails or passes green), so run the full command.
func fixedFullGate(label, cmd string) func(string, []string) string {
	return func(string, []string) string { return noteFull(label+" has no narrowed form", cmd) }
}

func gradleTargetGate(dir string, _ []string) string {
	tool := "gradle"
	if paths.FileExists(filepath.Join(dir, "gradlew")) {
		tool = "./gradlew"
	}
	return noteFull("gradle has no narrowed form", tool+" test")
}

// ctestTargetGate rebuilds, then runs from build/ when only that holds CTestTestfile.cmake; an empty run fails.
func ctestTargetGate(dir string, _ []string) string {
	cmd := "cmake --build . && ctest --no-tests=error"
	if !paths.FileExists(filepath.Join(dir, "CTestTestfile.cmake")) && paths.FileExists(filepath.Join(dir, "build", "CTestTestfile.cmake")) {
		cmd = "cmake --build build && ctest --test-dir build --no-tests=error"
	}
	return noteFull("ctest has no narrowed form", cmd)
}
