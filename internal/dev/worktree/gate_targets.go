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

// pythonTargetGate runs test files directly; any other file runs the pytest gate for its directory.
func pythonTargetGate(dir string, targets []string) string {
	var out []string
	for _, t := range targets {
		if base := filepath.Base(t); filepath.Ext(t) != "" && !strings.HasPrefix(base, "test_") && !strings.HasSuffix(base, "_test.py") {
			t = path.Dir(t)
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return pythonScopeGate(dir, out)
}

// npmTargetGate maps files to their directory; a file in scope adds --passWithNoTests for a directory with no tests.
func npmTargetGate(_ string, targets []string) string {
	var out []string
	file := false
	for _, t := range targets {
		if filepath.Ext(t) != "" {
			file = true
			t = path.Dir(t)
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	if file {
		return "npm test -- --passWithNoTests " + shellQuoteAll(out)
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

// ctestTargetGate runs from build/ when only that holds CTestTestfile.cmake; --no-tests=error fails an empty run.
func ctestTargetGate(dir string, _ []string) string {
	cmd := "ctest --no-tests=error"
	if !paths.FileExists(filepath.Join(dir, "CTestTestfile.cmake")) && paths.FileExists(filepath.Join(dir, "build", "CTestTestfile.cmake")) {
		cmd = "ctest --test-dir build --no-tests=error"
	}
	return noteFull("ctest has no narrowed form", cmd)
}
