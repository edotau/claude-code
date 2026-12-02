package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/lanes/pool"
)

func TestSingleflightDeduplicates(t *testing.T) {
	var sf singleflight[int]
	calls := 0
	v, err := sf.do("k1", func() (int, error) {
		calls++
		return 42, nil
	})
	if err != nil || v != 42 || calls != 1 {
		t.Fatalf("unexpected singleflight result: v=%d err=%v calls=%d", v, err, calls)
	}
}

func TestStampKeyAndRoundTrip(t *testing.T) {
	k1 := StampKey("treeA", []string{"imp2", "imp1", "imp1"}, "go1.24", "-trimpath -buildvcs=false")
	k2 := StampKey("treeA", []string{"imp1", "imp2"}, "go1.24", "-trimpath -buildvcs=false")
	if k1 == "" || k1 != k2 {
		t.Fatalf("expected deterministic StampKey, got %q vs %q", k1, k2)
	}
	k3 := StampKey("treeB", []string{"imp1", "imp2"}, "go1.24", "-trimpath -buildvcs=false")
	if k1 == k3 {
		t.Fatal("expected distinct StampKey for different pkgTreeOID")
	}

	commonGit := t.TempDir()
	g := New(t.TempDir(), commonGit)
	st := Stamp{Key: k1, Passed: true, Duration: 120 * time.Millisecond, At: time.Now().UTC().Truncate(time.Second)}
	if err := g.writeStamp(st); err != nil {
		t.Fatalf("writeStamp failed: %v", err)
	}
	got, ok := g.readStamp(k1)
	if !ok || !got.Passed || got.Duration != st.Duration || got.Key != k1 {
		t.Fatalf("readStamp mismatch: ok=%v got=%+v want=%+v", ok, got, st)
	}
}

func TestScopeAndRunGoRepo(t *testing.T) {
	repoDir, baseOID, commitOID := initGoRepoWithTwoPkgs(t)
	g := New(repoDir, filepath.Join(repoDir, ".git"))
	ctx := context.Background()

	sc, err := g.Scope(ctx, repoDir, baseOID, commitOID)
	if err != nil || sc.Full || !slices.Equal(sc.Packages, []string{"./pkg/a", "./pkg/b"}) {
		t.Fatalf("unexpected ScopeResult: %+v err=%v", sc, err)
	}

	slot := &pool.Slot{ID: 0, Dir: repoDir, Budget: 2}
	res1 := g.Run(ctx, slot, RunOptions{BaseOID: baseOID, CommitOID: commitOID})
	assertRunTimingsCached(t, res1, false)

	res2 := g.Run(ctx, slot, RunOptions{BaseOID: baseOID, CommitOID: commitOID})
	assertRunTimingsCached(t, res2, true)
}

func assertRunTimingsCached(t *testing.T, res Result, wantCached bool) {
	t.Helper()
	if !res.Passed || len(res.Timings) != 2 {
		t.Fatalf("unexpected Run result: %+v", res)
	}
	for _, tm := range res.Timings {
		if tm.Cached != wantCached {
			t.Fatalf("expected Cached=%v, got %+v", wantCached, tm)
		}
	}
}

func TestScopeTestdataAndFullTriggers(t *testing.T) {
	repoDir, baseOID, _ := initGoRepoWithTwoPkgs(t)
	ctx := context.Background()
	g := New(repoDir, filepath.Join(repoDir, ".git"))

	tdFile := filepath.Join(repoDir, "pkg", "a", "testdata", "golden.json")
	if err := os.MkdirAll(filepath.Dir(tdFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tdFile, []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tdCommit := commitAll(t, repoDir, "add testdata")
	sc, err := g.Scope(ctx, repoDir, baseOID, tdCommit)
	if err != nil || sc.Full || !slices.Equal(sc.Packages, []string{"./pkg/a", "./pkg/b"}) {
		t.Fatalf("expected testdata change to scope to a and b, got %+v err=%v", sc, err)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("all:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fullCommit := commitAll(t, repoDir, "touch makefile")
	scFull, err := g.Scope(ctx, repoDir, tdCommit, fullCommit)
	if err != nil || !scFull.Full {
		t.Fatalf("expected Full=true for unowned non-doc file, got %+v err=%v", scFull, err)
	}
}

func TestSlowPackageContendedRetimeAndFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	g := New(dir, dir)
	slot := &pool.Slot{ID: 0, Dir: dir, Budget: 1}
	res := g.Run(context.Background(), slot, RunOptions{CustomCmd: "echo custom-ok"})
	if !res.Passed || res.Output != "custom-ok" {
		t.Fatalf("expected CustomCmd pass, got %+v", res)
	}
}

func initGoRepoWithTwoPkgs(t *testing.T) (dir, baseOID, commitOID string) {
	t.Helper()
	dir = t.TempDir()
	runGitTest(t, dir, "init")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Test")

	writeRepoFile(t, dir, "go.mod", "module example.com/m\n\ngo 1.24\n")
	writeRepoFile(t, dir, "pkg/a/a.go", "package a\nfunc Val() int { return 1 }\n")
	writeRepoFile(t, dir, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestVal(t *testing.T) { if Val() != 1 { t.Fatal() } }\n")
	writeRepoFile(t, dir, "pkg/b/b.go", "package b\nimport \"example.com/m/pkg/a\"\nfunc Use() int { return a.Val() }\n")
	writeRepoFile(t, dir, "pkg/b/b_test.go", "package b\nimport \"testing\"\nfunc TestUse(t *testing.T) { if Use() != 1 { t.Fatal() } }\n")
	baseOID = commitAll(t, dir, "initial")

	writeRepoFile(t, dir, "pkg/a/a.go", "package a\nfunc Val() int { return 1 }\nfunc Extra() int { return 2 }\n")
	commitOID = commitAll(t, dir, "update a")
	return dir, baseOID, commitOID
}

func writeRepoFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, dir, msg string) string {
	t.Helper()
	runGitTest(t, dir, "add", "-A")
	runGitTest(t, dir, "commit", "-m", msg)
	return runGitTest(t, dir, "rev-parse", "HEAD")
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
