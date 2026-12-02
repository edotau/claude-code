package seed

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	return dir
}

func TestIncludePathsWorktreeIncludeAndFallback(t *testing.T) {
	outside := t.TempDir()
	dir := newRepo(t, map[string]string{
		".gitignore":          ".env\nnode_modules/\nsecret.key\nlink\n*.txt\n!notes.txt\n",
		".worktreeinclude":    ".env\nnode_modules\nlink\n*.txt\n../evil\n",
		".env":                "A=1\n",
		"secret.key":          "k\n",
		"node_modules/p/i.js": "x\n",
		"tracked.txt":         "t\n",
		"notes.txt":           "n\n",
		"ignored.txt":         "i\n",
	})
	gitIn(t, dir, "add", "-f", "tracked.txt")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	got, err := IncludePaths(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{".env", "ignored.txt", "node_modules"}
	if !slices.Equal(got, want) {
		t.Fatalf("IncludePaths = %v, want %v", got, want)
	}
}

func TestIncludePathsFallbackAndTraversal(t *testing.T) {
	dir := newRepo(t, map[string]string{
		".gitignore":  ".env\n.venv/\n",
		".env":        "A=1\n",
		".venv/bin/x": "x\n",
		"venv/bin/y":  "y\n", // present but not gitignored
	})
	got, err := IncludePaths(context.Background(), dir)
	if err != nil || !slices.Equal(got, []string{".env", ".venv"}) {
		t.Fatalf("fallback = %v err=%v", got, err)
	}
	for _, bad := range []string{"", "..", "../x", "a/../../x", "/abs"} {
		if isSafeRel(bad) {
			t.Errorf("isSafeRel(%q) = true", bad)
		}
	}
	if !isSafeRel("a/b") || validRelPath(dir, "../x") {
		t.Error("safe/unsafe relpath classification wrong")
	}
	if got := collapseDirs([]string{"a/b", "a", "c", "a"}); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("collapseDirs = %v", got)
	}
}

func TestClonePathAndAllocatePort(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeFile(t, filepath.Join(src, "f.txt"), "one")
	writeFile(t, filepath.Join(src, "sub", "g.txt"), "two")
	if err := os.Symlink("f.txt", filepath.Join(src, "ln")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "out", "deep", "dst")
	if err := ClonePath(src, dst); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(dst, "f.txt"), "one")
	assertContent(t, filepath.Join(dst, "sub", "g.txt"), "two")
	if target, err := os.Readlink(filepath.Join(dst, "ln")); err != nil || target != "f.txt" {
		t.Fatalf("symlink = %q err=%v", target, err)
	}

	file := filepath.Join(root, "single")
	writeFile(t, file, "solo")
	fdst := filepath.Join(root, "single-copy")
	writeFile(t, filepath.Join(root, "keep"), "keep")
	if err := ClonePath(file, fdst); err != nil {
		t.Fatal(err)
	}
	assertContent(t, fdst, "solo")
	if err := ClonePath(file, filepath.Join(root, "keep")); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(root, "keep"), "keep")
	checkAllocatePort(t)
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q err=%v, want %q", path, got, err, want)
	}
}

func inRange(p int) bool { return p >= portBase && p < portBase+portSpan }

func checkAllocatePort(t *testing.T) {
	t.Helper()
	p1, err := AllocatePort("/repo", "lane")
	if err != nil || !inRange(p1) {
		t.Fatalf("port = %d err=%v", p1, err)
	}
	if p2, err := AllocatePort("/repo", "lane"); err != nil || p2 != p1 {
		t.Fatalf("not deterministic: %d vs %d err=%v", p1, p2, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p1))
	if err != nil {
		t.Skipf("port %d taken concurrently: %v", p1, err)
	}
	defer ln.Close()
	if p3, err := AllocatePort("/repo", "lane"); err != nil || p3 == p1 || !inRange(p3) {
		t.Fatalf("busy-port probe = %d err=%v", p3, err)
	}
}
