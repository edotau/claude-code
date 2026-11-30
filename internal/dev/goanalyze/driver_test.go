package goanalyze

import (
	"go/token"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis"
)

// Non-overlapping edits apply together; a fix overlapping an earlier edit is skipped whole.
func TestFixPlanningAppliesAndSkipsOverlap(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.go")
	body := "package a\n\nvar x = 1\nvar y = 2\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f := fset.AddFile(p, -1, len(body))
	f.SetLinesForContent([]byte(body))
	fix := func(from, to int, text string) analysis.SuggestedFix {
		return analysis.SuggestedFix{TextEdits: []analysis.TextEdit{{Pos: f.Pos(from), End: f.Pos(to), NewText: []byte(text)}}}
	}
	env := fixEnv{cwd: dir, src: sources{}, gen: generated{}, snaps: map[string][]byte{}, loaded: map[string][]byte{p: []byte(body)}}
	have := map[string][]edit{}
	i1, i2 := 19, 29 // offsets of "1" and "2"
	first, _, ok := planGroup(fset, fix(i1, i1+1, "10"), have, env)
	if !ok {
		t.Fatal("first fix rejected")
	}
	have[p] = append(have[p], first[p]...)
	if _, _, ok := planGroup(fset, fix(i1, i1+1, "11"), have, env); ok {
		t.Fatal("overlapping fix was planned")
	}
	second, _, ok := planGroup(fset, fix(i2, i2+1, "20"), have, env)
	if !ok {
		t.Fatal("non-overlapping fix rejected")
	}
	have[p] = append(have[p], second[p]...)
	if err := writeGroups([]map[string][]edit{have}, env.snaps, dir, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if want := "package a\n\nvar x = 10\nvar y = 20\n"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
