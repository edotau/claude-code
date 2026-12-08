package analyze

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolishFilesGoQualityAndFormat(t *testing.T) {
	dir := t.TempDir()
	goFile := filepath.Join(dir, "long.go")
	longComment := "// " + strings.Repeat("a", 125)
	src := "package p\n" + longComment + "\nfunc   Foo( x int )int{return x+1}\n"
	if err := os.WriteFile(goFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	res := PolishFiles(context.Background(), []string{goFile})
	if len(res.Format.Formatted) != 1 || res.Format.Formatted[0] != goFile {
		t.Fatalf("Formatted = %v, want [%s]", res.Format.Formatted, goFile)
	}
	if len(res.Findings) != 1 || res.Findings[0].Rule != "comment_length" {
		t.Fatalf("Findings = %+v, want 1 comment_length finding", res.Findings)
	}
}

func TestLintFilesShellAndJSON(t *testing.T) {
	dir := t.TempDir()
	badSh := filepath.Join(dir, "broken.sh")
	if err := os.WriteFile(badSh, []byte("if [ 1 -eq 1 ]; then\n  echo hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badJSON := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(badJSON, []byte(`{"a": }`), 0o644); err != nil {
		t.Fatal(err)
	}
	findings := LintFiles(context.Background(), []string{badSh, badJSON})
	rules := map[string]bool{}
	for _, f := range findings {
		rules[f.Rule] = true
	}
	if !rules["shell-syntax"] || !rules["json-syntax"] {
		t.Fatalf("LintFiles findings = %+v, want shell-syntax and json-syntax", findings)
	}
}

func TestLintGoControlDepthChainedElseIf(t *testing.T) {
	dir := t.TempDir()
	goFile := filepath.Join(dir, "depth.go")
	src := `package p

func okChain(x int) int {
	if x == 1 {
		return 1
	} else if x == 2 {
		return 2
	} else if x == 3 {
		return 3
	} else if x == 4 {
		return 4
	} else if x == 5 {
		return 5
	}
	return 0
}

func tooDeep(a, b, c, d, e bool) int {
	if a {
		if b {
			if c {
				if d {
					if e {
						return 1
					}
				}
			}
		}
	}
	return 0
}
`
	if err := os.WriteFile(goFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	findings := LintFiles(context.Background(), []string{goFile})
	if len(findings) != 1 || findings[0].Rule != "nesting_depth" {
		t.Fatalf("findings = %+v, want 1 nesting_depth finding for tooDeep only", findings)
	}
}
