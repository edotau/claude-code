package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func initTestRepo(t *testing.T) (dir, base, tip string) {
	t.Helper()
	dir = t.TempDir()
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "config", "user.name", "Test")
	runGitTest(t, dir, "config", "user.email", "test@example.com")

	writeTestFile(t, filepath.Join(dir, "file.txt"), "one\n")
	runGitTest(t, dir, "add", "file.txt")
	runGitTest(t, dir, "commit", "-m", "initial")
	base = runGitTest(t, dir, "rev-parse", "HEAD")

	writeTestFile(t, filepath.Join(dir, "file.txt"), "one\ntwo\n")
	runGitTest(t, dir, "add", "file.txt")
	runGitTest(t, dir, "commit", "-m", "second")
	tip = runGitTest(t, dir, "rev-parse", "HEAD")
	return dir, base, tip
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = proc.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestStoreEmptyAndMissing(t *testing.T) {
	dir, base, tip := initTestRepo(t)
	s := NewStore(dir)
	ctx := context.Background()

	emptyID, err := s.PatchID(ctx, base, base)
	if err != nil {
		t.Fatalf("PatchID(base, base): %v", err)
	}
	if emptyID != "" {
		t.Fatalf("PatchID(base, base) = %q; want empty", emptyID)
	}

	patchID, err := s.PatchID(ctx, base, tip)
	if err != nil {
		t.Fatalf("PatchID(base, tip): %v", err)
	}
	if _, ok, err := s.Recorded(ctx, patchID); err != nil || ok {
		t.Fatalf("Recorded before Record = ok=%v, err=%v; want false, nil", ok, err)
	}
}

func TestStoreRecordAndRecordedForRange(t *testing.T) {
	dir, base, tip := initTestRepo(t)
	s := NewStore(dir)
	ctx := context.Background()

	patchID, err := s.PatchID(ctx, base, tip)
	if err != nil {
		t.Fatalf("PatchID(base, tip): %v", err)
	}

	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	want := Verdict{
		PatchID:      patchID,
		Clean:        true,
		Round:        2,
		Reviewers:    []string{"codex", "gemini"},
		FindingsOpen: 0,
		RecordedAt:   now,
	}
	if err := s.Record(ctx, tip, want); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, ok, err := s.RecordedForRange(ctx, base, tip)
	if err != nil || !ok {
		t.Fatalf("RecordedForRange = ok=%v, err=%v; want true, nil", ok, err)
	}
	assertVerdict(t, got, patchID, tip, now)
}

func assertVerdict(t *testing.T, got Verdict, patchID, commitOID string, recordedAt time.Time) {
	t.Helper()
	if got.PatchID != patchID || !got.Clean || got.Round != 2 {
		t.Fatalf("got verdict core = %+v; want patchID=%s clean=true round=2", got, patchID)
	}
	if got.CommitOID != commitOID || !got.RecordedAt.Equal(recordedAt) {
		t.Fatalf("got verdict meta = %+v; want commitOID=%s recordedAt=%v", got, commitOID, recordedAt)
	}
}
