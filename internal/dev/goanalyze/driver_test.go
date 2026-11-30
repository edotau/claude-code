package goanalyze

import (
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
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
	first, _, reason := planGroup(fset, fix(i1, i1+1, "10"), have, env)
	if reason != "" {
		t.Fatal("first fix rejected")
	}
	have[p] = append(have[p], first[p]...)
	if _, _, reason := planGroup(fset, fix(i1, i1+1, "11"), have, env); reason == "" {
		t.Fatal("overlapping fix was planned")
	}
	second, _, reason := planGroup(fset, fix(i2, i2+1, "20"), have, env)
	if reason != "" {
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

func TestClassifyAndMergeGroups(t *testing.T) {
	a := edit{start: 1, end: 3, text: "x"}
	for name, tc := range map[string]struct {
		e            edit
		dup, overlap bool
	}{
		"duplicate": {a, true, false},
		"overlap":   {edit{start: 2, end: 4, text: "y"}, false, true},
		"disjoint":  {edit{start: 5, end: 6, text: "z"}, false, false},
	} {
		dup, overlap := classify([]edit{a}, tc.e)
		if dup != tc.dup || overlap != tc.overlap {
			t.Errorf("%s: got dup=%v overlap=%v", name, dup, overlap)
		}
	}
	m := mergeGroups([]map[string][]edit{{"f": {a}}, {"f": {a, {start: 5, end: 6, text: "z"}}}})
	if len(m["f"]) != 2 {
		t.Fatalf("merged %v, want 2 edits", m["f"])
	}
}

func TestRenderEditedRejections(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.go")
	body := []byte("package a\n\nvar x = 1\n")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, reason, err := renderEdited(p, nil, []byte("other")); err != nil || reason == "" {
		t.Fatalf("stale: reason=%q err=%v", reason, err)
	}
	if _, reason, err := renderEdited(p, []edit{{start: 0, end: 7, text: "+++"}}, body); err != nil || reason == "" {
		t.Fatalf("unparsable: reason=%q err=%v", reason, err)
	}
	if _, reason, err := renderEdited(p, []edit{{start: 0, end: 999}}, body); err != nil || reason == "" {
		t.Fatalf("range: reason=%q err=%v", reason, err)
	}
}

func TestWriteGroupsDropsBadGroup(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "good.go"), filepath.Join(dir, "bad.go")
	body := []byte("package a\n\nvar x = 1\n")
	for _, p := range []string{good, bad} {
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snaps := map[string][]byte{good: body, bad: body}
	groups := []map[string][]edit{
		{good: {{start: 19, end: 20, text: "2"}}},
		{good: {{start: 19, end: 20, text: "2"}}, bad: {{start: 0, end: 7, text: "+++"}}},
	}
	if err := writeGroups(groups, snaps, dir, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(good); string(got) != "package a\n\nvar x = 2\n" {
		t.Fatalf("good = %q", got)
	}
	if got, _ := os.ReadFile(bad); string(got) != string(body) {
		t.Fatalf("bad changed: %q", got)
	}
}

func TestCommitAllRollsBack(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "missing", "b.txt") // parent absent: write fails after a
	if err := os.WriteFile(a, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := commitAll(map[string][]byte{a: []byte("new"), b: []byte("new")}, map[string][]byte{a: []byte("old"), b: []byte("old")})
	if err == nil {
		t.Fatal("expected error")
	}
	if got, _ := os.ReadFile(a); string(got) != "old" {
		t.Fatalf("a = %q, want rolled back", got)
	}
}

// End to end: -fix on a package applies the perfsprint rewrite and adds its import.
func TestApplyFixesRewritesPackage(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.go")
	for name, body := range map[string]string{
		"go.mod": "module example.com/a\n\ngo 1.24\n",
		"a.go":   "package a\n\nimport \"fmt\"\n\nfunc Num(i int) string { return fmt.Sprintf(\"%d\", i) }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyFixes([]string{"./..."}, dir, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(src)
	if !strings.Contains(string(got), "strconv.Itoa(i)") || strings.Contains(string(got), "fmt.Sprintf") {
		t.Fatalf("a.go not rewritten:\n%s", got)
	}
}

// A fix target outside cwd is dropped, never rebased onto a local file with the same name.
func TestFixTargetRejectsOutsidePaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := fixEnv{cwd: dir}
	for _, file := range []string{filepath.Join(t.TempDir(), "a.go"), "a.go"} {
		if p, ok := v.target(file, 1); ok {
			t.Errorf("target(%s) = %s, want rejected", file, p)
		}
	}
}

func TestWithin(t *testing.T) {
	for file, want := range map[string]bool{"/c/a.go": true, "/c/..foo.go": true, "/c/../a.go": false, "/x/a.go": false, "/c": true} {
		if got := within("/c", file); got != want {
			t.Errorf("%s: got %v, want %v", file, got, want)
		}
	}
}
