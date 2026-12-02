package live

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func commit(t *testing.T, dir, msg string, files map[string]string) string {
	t.Helper()
	for n, b := range files {
		writeFile(t, dir, n, b)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

const tenLines = "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"

// newRepo returns a repo on main with a.txt (ten lines) and unrelated.txt, plus the base commit OID.
func newRepo(t *testing.T) (dir, base string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "t")
		t.Setenv(k+"_EMAIL", "t@example.com")
	}
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	base = commit(t, dir, "base", map[string]string{"a.txt": tenLines, "unrelated.txt": "u\n"})
	return dir, base
}

func assertNoStashRef(t *testing.T, dir string) {
	t.Helper()
	if err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "refs/stash").Run(); err == nil {
		t.Fatal("refs/stash exists; Advance must not write it")
	}
}

func TestAdvanceFastPathAndUnrelatedDirt(t *testing.T) {
	dir, base := newRepo(t)
	next := commit(t, dir, "next", map[string]string{"a.txt": tenLines + "11\n"})
	git(t, dir, "reset", "-q", "--hard", base)
	writeFile(t, dir, "unrelated.txt", "dirty\n")
	writeFile(t, dir, "new.txt", "untracked\n")

	rep, err := Advance(context.Background(), dir, base, next)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UsedStash || rep.StashOID != "" || len(rep.ConflictPaths) != 0 || rep.AfterOID != next {
		t.Fatalf("unexpected report %+v", rep)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != next {
		t.Fatalf("HEAD = %s, want %s", got, next)
	}
	if readFile(t, dir, "unrelated.txt") != "dirty\n" || readFile(t, dir, "new.txt") != "untracked\n" {
		t.Fatal("unrelated dirt was not preserved")
	}
	assertNoStashRef(t, dir)
}

// landedTen returns a.txt with its last line replaced by last.
func landedTen(last string) string { return strings.TrimSuffix(tenLines, "10\n") + last + "\n" }

// diverge commits a.txt on main, rewinds to base and returns the landed commit.
func diverge(t *testing.T, dir, base, body string) string {
	t.Helper()
	next := commit(t, dir, "next", map[string]string{"a.txt": body})
	git(t, dir, "reset", "-q", "--hard", base)
	return next
}

func TestAdvanceOverlappingDirtCleanAndConflict(t *testing.T) {
	dir, base := newRepo(t)
	next := diverge(t, dir, base, landedTen("ten-landed"))
	writeFile(t, dir, "a.txt", "one-local\n"+strings.TrimPrefix(tenLines, "1\n"))

	rep, err := Advance(context.Background(), dir, base, next)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.UsedStash || rep.StashOID == "" || len(rep.ConflictPaths) != 0 || len(rep.MergedDirty) != 1 {
		t.Fatalf("clean merge report %+v", rep)
	}
	got := readFile(t, dir, "a.txt")
	if !strings.HasPrefix(got, "one-local\n") || !strings.HasSuffix(got, "ten-landed\n") {
		t.Fatalf("a.txt = %q; want both changes", got)
	}
	assertNoStashRef(t, dir)
}

func TestAdvanceOverlappingDirtConflict(t *testing.T) {
	dir, base := newRepo(t)
	next := diverge(t, dir, base, landedTen("theirs"))
	writeFile(t, dir, "a.txt", landedTen("mine"))
	rep, err := Advance(context.Background(), dir, base, next)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.UsedStash || rep.StashOID == "" || len(rep.ConflictPaths) != 1 || rep.ConflictPaths[0] != "a.txt" {
		t.Fatalf("conflict report %+v", rep)
	}
	if got := readFile(t, dir, "a.txt"); !strings.Contains(got, "<<<<<<<") || !strings.Contains(got, "mine") {
		t.Fatalf("expected conflict markers, got %q", got)
	}
	assertNoStashRef(t, dir)
}

func TestAdvanceMovedAndNonFF(t *testing.T) {
	dir, base := newRepo(t)
	git(t, dir, "checkout", "-q", "-b", "side")
	side := commit(t, dir, "side", map[string]string{"side.txt": "s\n"})
	git(t, dir, "checkout", "-q", "main")
	head := commit(t, dir, "main2", map[string]string{"m.txt": "m\n"})

	if _, err := Advance(context.Background(), dir, base, side); !errors.Is(err, ErrTargetMoved) {
		t.Fatalf("err = %v, want ErrTargetMoved", err)
	}
	if _, err := Advance(context.Background(), dir, head, side); !errors.Is(err, ErrNotFastForward) {
		t.Fatalf("err = %v, want ErrNotFastForward", err)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
}

func TestAdvanceWithNonOverlappingDirtyAndStagedFile(t *testing.T) {
	dir, base := newRepo(t)
	next := diverge(t, dir, base, landedTen("ten-landed"))
	writeFile(t, dir, "a.txt", "one-local\n"+strings.TrimPrefix(tenLines, "1\n"))
	writeFile(t, dir, "unrelated.txt", "kept-dirty\n")
	writeFile(t, dir, "staged_new.txt", "brand-new\n")
	git(t, dir, "add", "staged_new.txt")

	rep, err := Advance(context.Background(), dir, base, next)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.UsedStash || len(rep.ConflictPaths) != 0 {
		t.Fatalf("unexpected report %+v", rep)
	}
	if readFile(t, dir, "unrelated.txt") != "kept-dirty\n" || readFile(t, dir, "staged_new.txt") != "brand-new\n" {
		t.Fatal("non-overlapping dirty or staged file lost")
	}
	if st := git(t, dir, "status", "--porcelain"); !strings.Contains(st, "A  staged_new.txt") {
		t.Fatalf("staged_new.txt not preserved in index: %q", st)
	}
	assertNoStashRef(t, dir)
}

func TestAdvanceStagedIndexConflictFallback(t *testing.T) {
	dir, base := newRepo(t)
	next := diverge(t, dir, base, landedTen("theirs"))
	writeFile(t, dir, "a.txt", landedTen("staged-mine"))
	git(t, dir, "add", "a.txt")
	writeFile(t, dir, "a.txt", "local-1\n"+strings.TrimPrefix(landedTen("staged-mine"), "1\n"))

	rep, err := Advance(context.Background(), dir, base, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ConflictPaths) != 1 || rep.ConflictPaths[0] != "a.txt" {
		t.Fatalf("expected conflict on a.txt, got %+v", rep)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != next {
		t.Fatalf("HEAD = %s, want %s", got, next)
	}
	assertNoStashRef(t, dir)
}

func TestRestoreOnMergeFailureKeepsBackupDirOnFailure(t *testing.T) {
	dir, _ := newRepo(t)
	backupDir := t.TempDir()
	backedFile := filepath.Join(backupDir, "keep.txt")
	writeFile(t, backupDir, "keep.txt", "precious\n")
	writeFile(t, dir, "blocker", "not-a-dir\n")

	err := restoreOnMergeFailure(context.Background(), gitx.New(dir), "", map[string]string{
		"blocker/keep.txt": backedFile,
	}, backupDir)
	if err == nil {
		t.Fatal("expected restore error when destination parent is a file")
	}
	if readFile(t, backupDir, "keep.txt") != "precious\n" {
		t.Fatal("backup file was deleted despite restore failure")
	}
}
