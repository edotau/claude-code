package goanalyze

import (
	"os"
	"path/filepath"
	"testing"

	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

// Each exclusion mirrors one .golangci.yml rule: it drops its own linter's finding and leaves the others.
func TestExclusionsMirrorConfig(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.go")
	body := "package a\n\tdefer f.Close()\n\tfmt.Fprintln(w, x)\n\tdo()\n"
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s := sources{}
	for _, c := range []struct {
		name string
		f    Finding
		keep bool
	}{
		{"errcheck in a test file", Finding{Path: "x/a_test.go", Line: 4, Tool: "errcheck", file: src}, false},
		{"staticcheck in a test file", Finding{Path: "x/a_test.go", Line: 4, Tool: "staticcheck", file: src}, true},
		{"forbidigo in the proc package", Finding{Path: "internal/platform/proc/p.go", Line: 4, Tool: "forbidigo", file: src}, false},
		{"forbidigo elsewhere", Finding{Path: "internal/cli/p.go", Line: 4, Tool: "forbidigo", file: src}, true},
		{"errcheck on fmt.Fprint", Finding{Path: "x/a.go", Line: 3, Tool: "errcheck",
			Message: "Error return value of `fmt.Fprintln` is not checked", file: src}, false},
		{"errcheck on a deferred Close", Finding{Path: "x/a.go", Line: 2, Tool: "errcheck", file: src}, false},
		{"errcheck on a plain call", Finding{Path: "x/a.go", Line: 4, Tool: "errcheck", file: src}, true},
		{"anything under memory/", Finding{Path: "memory/x.go", Line: 4, Tool: "staticcheck", file: src}, false},
	} {
		if got := s.keep(c.f); got != c.keep {
			t.Errorf("%s: keep = %v, want %v", c.name, got, c.keep)
		}
	}
}

// A suppression comment covers its own line, or the next line when it stands alone; a named list covers only those.
func TestDirectiveScope(t *testing.T) {
	directive := "//" + "nolint" // built at run time: the literal would be a suppression in this file
	dir := t.TempDir()
	src := filepath.Join(dir, "b.go")
	body := "package b\n" +
		"call() " + directive + ":errcheck\n" + // line 2
		directive + ":noctx\n" + // line 3, alone
		"get()\n" + // line 4
		"x := 1 " + directive + "\n" + // line 5: trailing, covers line 5 only
		"other()\n" // line 6
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s := sources{}
	for _, c := range []struct {
		line int
		tool string
		keep bool
	}{{2, "errcheck", false}, {2, "noctx", true}, {4, "noctx", false}, {4, "errcheck", true},
		{5, "staticcheck", false}, {6, "staticcheck", true}} {
		if got := s.keep(Finding{Path: "x/b.go", Line: c.line, Tool: c.tool, file: src}); got != c.keep {
			t.Errorf("line %d %s: keep = %v, want %v", c.line, c.tool, got, c.keep)
		}
	}
}
