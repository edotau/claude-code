package diff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// buildScopeRepo commits a two-package module, then a change: a modified file, a rename, and a binary file.
func buildScopeRepo(t *testing.T) string {
	t.Helper()
	dir := hosttest.Repo(t)
	hosttest.WriteRel(t, dir, "go.mod", "module example.com/m\n")
	hosttest.WriteRel(t, dir, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	hosttest.WriteRel(t, dir, "b/b.go", "package b\n\nimport \"example.com/m/a\"\n\nvar _ = a.A\n")
	hosttest.In(t, dir, "add", "-A")
	hosttest.In(t, dir, "commit", "-q", "-m", "base")

	hosttest.WriteRel(t, dir, "a/a.go", "package a\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n")
	hosttest.In(t, dir, "mv", "b/b.go", "b/bb.go")
	hosttest.WriteRel(t, dir, "data/blob.bin", "\x00\x01\x02")
	hosttest.In(t, dir, "add", "-A")
	hosttest.In(t, dir, "commit", "-q", "-m", "change")
	return dir
}

func TestRunScopeEndToEnd(t *testing.T) {
	t.Setenv("GOWORK", "off")
	dir := buildScopeRepo(t)
	var stdout, stderr bytes.Buffer
	code := RunScope([]string{"--repo", dir, "--range", "HEAD~1..HEAD", "--importers", "--format", "json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr=%s", code, stderr.String())
	}
	var got scopeResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", stdout.String(), err)
	}
	want := scopeResult{
		Files: []scopeFile{
			{Path: "a/a.go", Bytes: 160}, // two added lines
			{Path: "b/bb.go", Bytes: 0},  // pure rename: the new path, no lines
			{Path: "data/blob.bin", Bytes: 0},
		},
		Packages: []scopePackage{
			{Dir: "a", Files: []string{"a/a.go"}, Importers: []string{"b"}},
			{Dir: "b", Files: []string{"b/bb.go"}, Importers: []string{}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestScopeExplicitExcludedRoot(t *testing.T) {
	for _, excluded := range []string{"vendor", "node_modules", ".venv", "testdata"} {
		t.Run(excluded, func(t *testing.T) {
			dir := t.TempDir()
			hosttest.WriteRel(t, dir, excluded+"/lib.go", "package lib\n")
			hosttest.WriteRel(t, dir, excluded+"/nested/lib.go", "package lib\n")
			hosttest.WriteRel(t, dir, "keep.go", "package keep\n")
			for _, root := range []string{excluded, excluded + "/lib.go", excluded + "/nested", "."} {
				t.Run(root, func(t *testing.T) {
					got, err := scopeFiles(dir, "", []string{root, "keep.go"})
					if err != nil {
						t.Fatal(err)
					}
					want := []scopeFile{{Path: "keep.go", Bytes: int64(len("package keep\n"))}}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("source files under %q = %v, want %v", root, got, want)
					}
				})
			}
		})
	}
}

func TestScopeSourceSymlinks(t *testing.T) {
	hosttest.SkipOnWindows(t, "symlinks")
	dir := t.TempDir()
	body := strings.Repeat("x", 1000)
	hosttest.WriteRel(t, dir, "real.go", body)
	if err := os.Symlink("real.go", filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.txt", filepath.Join(dir, "dangling.go")); err != nil {
		t.Fatal(err)
	}
	got, err := scopeFiles(dir, "", []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	want := []scopeFile{
		{Path: "alias.go", Bytes: int64(len(body))},
		{Path: "real.go", Bytes: int64(len(body))},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("symlink files = %v, want target size and no dangling link: %v", got, want)
	}
}

func TestRunScopeValidationUsesStderr(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"invalid format", []string{"--format", "xml", "--range", "HEAD~1..HEAD"}, "xml"},
		{"missing range and paths", nil, "scope needs --range or --paths"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := RunScope(tc.args, &stdout, &stderr); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

func TestRunScopeEdges(t *testing.T) {
	dir := buildScopeRepo(t)

	t.Run("empty range lists no files", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunScope([]string{"--repo", dir, "--range", "HEAD..HEAD", "--format", "json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit = %d, stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"files": []`) {
			t.Errorf("want empty files array, got %s", stdout.String())
		}
	})

	t.Run("paths lists source files only, sized on disk", func(t *testing.T) {
		info, err := os.Stat(filepath.Join(dir, "a", "a.go"))
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := RunScope([]string{"--repo", dir, "--paths", "a,data"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit = %d, stderr=%s", code, stderr.String())
		}
		if want := fmt.Sprintf("%d a/a.go\n", info.Size()); stdout.String() != want {
			t.Errorf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("bad range exits 1 with Error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunScope([]string{"--repo", dir, "--range", "nosuchref..HEAD"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if !strings.HasPrefix(stderr.String(), "Error: ") {
			t.Errorf("stderr = %q, want an Error: line", stderr.String())
		}
	})
}

// GoImportGraph maps each package to its importers whether the root path has a space or is reached through a symlink.
func TestGoImportersRootPaths(t *testing.T) {
	hosttest.SkipOnWindows(t, "symlinks")
	t.Setenv("GOWORK", "off")
	module := func(root, pkgDir string) {
		hosttest.WriteRel(t, root, "go.mod", "module example.com/m\n")
		hosttest.WriteRel(t, root, pkgDir+"a/a.go", "package a\n")
		hosttest.WriteRel(t, root, pkgDir+"b/b.go", "package b\nimport _ \"example.com/m/"+pkgDir+"a\"\n")
	}
	for _, tc := range []struct {
		name, pkgDir string
		root         func(t *testing.T, pkgDir string) string
	}{
		{"space in path", "", func(t *testing.T, pkgDir string) string {
			root := filepath.Join(t.TempDir(), "my repo")
			module(root, pkgDir)
			return root
		}},
		{"space in path, nested packages", "internal/", func(t *testing.T, pkgDir string) string {
			root := filepath.Join(t.TempDir(), "my repo")
			module(root, pkgDir)
			return root
		}},
		{"symlinked root", "internal/", func(t *testing.T, pkgDir string) string {
			real := filepath.Join(t.TempDir(), "real")
			module(real, pkgDir)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := GoImportGraph(context.Background(), tc.root(t, tc.pkgDir), GoList{})
			if err != nil {
				t.Fatal(err)
			}
			got := graph.Importers
			want := map[string][]string{tc.pkgDir + "a": {tc.pkgDir + "b"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("importers = %#v, want %#v", got, want)
			}
		})
	}
}

func TestRunScopeTextIncludesImporters(t *testing.T) {
	t.Setenv("GOWORK", "off")
	dir := buildScopeRepo(t)
	var stdout, stderr bytes.Buffer
	args := []string{"--repo", dir, "--range", "HEAD~1..HEAD", "--importers", "--format", "text"}
	if code := RunScope(args, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr=%s", code, stderr.String())
	}
	want := "160 a/a.go\n0 b/bb.go\n0 data/blob.bin\npkg a importers: b\npkg b importers: -\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want file listing and package importers %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}

func TestRunScopeCaps(t *testing.T) {
	lines := func(n int) string { return "package p\n" + strings.Repeat("\n", n-1) }
	imports := func(n int) string {
		var b strings.Builder
		b.WriteString("package p\n\nimport (\n")
		for i := range n {
			fmt.Fprintf(&b, "\t_ \"example.com/m/i%d\"\n", i)
		}
		b.WriteString(")\n")
		return b.String()
	}
	dir := hosttest.Repo(t)
	for name, body := range map[string]string{
		"over.go": lines(1201), "edge.go": lines(1200), "big_test.go": lines(1500), "huge_test.go": lines(1501),
		"many.go": imports(26), "some.go": imports(25),
	} {
		hosttest.WriteRel(t, dir, name, body)
	}
	for _, tc := range []struct {
		path, out string
		code      int
	}{
		{"over.go", "OVER over.go lines=1201 cap=1200\n", 1},
		{"edge.go", "ok\n", 0},
		{"big_test.go", "ok\n", 0},
		{"huge_test.go", "OVER huge_test.go lines=1501 cap=1500\n", 1},
		{"some.go", "ok\n", 0},
		{"many.go", "OVER many.go imports=26 cap=25\n", 1},
	} {
		var stdout, stderr bytes.Buffer
		code := RunScope([]string{"--repo", dir, "--paths", tc.path, "--caps"}, &stdout, &stderr)
		if code != tc.code || stdout.String() != tc.out {
			t.Errorf("%s: exit %d out %q, want exit %d out %q (stderr %s)", tc.path, code, stdout.String(), tc.code, tc.out, stderr.String())
		}
	}
}
