//go:build regression

package eval

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func historyRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := command(t.Context(), root, "git", "cat-file", "-e", indexFix); err != nil {
		t.Skip("historical controls require full repository history")
	}
	return root
}

func replaceProbeFunction(t *testing.T, path, name, body string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name {
			continue
		}
		start, end := fset.Position(fn.Body.Pos()).Offset, fset.Position(fn.Body.End()).Offset
		raw = append(append(append([]byte{}, raw[:start]...), []byte(body)...), raw[end:]...)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("missing function %s", name)
}

func TestCodingIndexProbeRejectsDegenerateCandidates(t *testing.T) {
	root := historyRoot(t)
	for _, tc := range []struct{ name, body string }{
		{"RenderHostIndex", "{ return \"# Memory\\n\" }"},
		{"WriteIndex", "{ return false, errors.New(\"fixture failure\") }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := codingSpecimens()[2]
			s.Base = indexFix
			dir := t.TempDir()
			if err := specimenRepo(t.Context(), root, dir, s); err != nil {
				t.Fatal(err)
			}
			replaceProbeFunction(t, filepath.Join(dir, s.Allowed[0]), tc.name, tc.body)
			if _, err := specimenGit(t.Context(), dir, "commit", "-qam", "Degenerate candidate"); err != nil {
				t.Fatal(err)
			}
			sha, err := specimenGit(t.Context(), dir, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			g, err := grade(t.Context(), dir, "index", "first", codingAttempt{Commit: strings.TrimSpace(sha)})
			if err != nil || g.Passed || !strings.Contains(g.Detail, "index content:") {
				t.Fatalf("degenerate implementation passed: %+v %v", g, err)
			}
		})
	}
}

func TestCodingFrozenPromptsExcludeSolutionHistory(t *testing.T) {
	specimens, err := freezeSpecimens(t.Context(), historyRoot(t), []string{"script", "cursor", "index"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specimens {
		if digest(s.Prompt) != s.PromptHash {
			t.Fatal("prompt digest differs")
		}
		for _, secret := range []string{scriptBase, cursorBase, cursorFix, indexFix, "git log", "probe.go"} {
			if strings.Contains(s.Prompt, secret) {
				t.Fatalf("%s prompt includes history or grader: %s", s.Name, secret)
			}
		}
	}
}

func TestCodingHistoricalPatchRoundTrip(t *testing.T) {
	root := historyRoot(t)
	s := codingSpecimens()[0]
	patch, err := command(t.Context(), root, "git", "diff", s.Base, cursorBase, "--", s.Allowed[0], s.Allowed[1], s.Allowed[2])
	if err != nil {
		t.Fatal(err)
	}
	patch, err = responsePatch(patch, s.Allowed)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := specimenRepo(t.Context(), root, dir, s); err != nil {
		t.Fatal(err)
	}
	sha, err := applyCandidate(t.Context(), dir, s, patch)
	if err != nil {
		t.Fatal(err)
	}
	g, err := grade(t.Context(), dir, s.Name, "first", codingAttempt{Commit: sha})
	if err != nil || !g.Passed {
		t.Fatalf("historical patch did not pass through collector: %+v %v", g, err)
	}
}
