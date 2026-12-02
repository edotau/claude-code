package review

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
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

func TestStoreRecordConcurrent(t *testing.T) {
	dir, _, tip := initTestRepo(t)
	s := NewStore(dir)
	ctx := context.Background()
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pid := fmt.Sprintf("patch-%02d", idx)
			errs <- s.Record(ctx, tip, Verdict{PatchID: pid, Clean: true, Round: 1})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Record failed: %v", err)
		}
	}
	for i := range n {
		pid := fmt.Sprintf("patch-%02d", i)
		if v, ok, err := s.Recorded(ctx, pid); err != nil || !ok || !v.Clean {
			t.Fatalf("Recorded(%s) = (%+v, %v, %v), want clean verdict", pid, v, ok, err)
		}
	}
}

func TestStoreLegacyNotesFallbackAndPerPatchRef(t *testing.T) {
	dir, base, tip := initTestRepo(t)
	s := NewStore(dir)
	ctx := context.Background()

	pid, err := s.PatchID(ctx, base, tip)
	if err != nil {
		t.Fatalf("PatchID: %v", err)
	}
	// Write a legacy git note directly and verify Recorded falls back to it.
	keyOID, err := s.keyBlobOID(ctx, pid)
	if err != nil {
		t.Fatalf("keyBlobOID: %v", err)
	}
	runGitTest(t, dir, "notes", "--ref="+NotesRef, "add", "-f", "-m",
		fmt.Sprintf(`{"patch_id":%q,"clean":true,"round":1}`, pid), keyOID)
	got, ok, err := s.Recorded(ctx, pid)
	if err != nil || !ok || !got.Clean {
		t.Fatalf("legacy Recorded = (%+v, %v, %v); want clean", got, ok, err)
	}

	// Recording writes a per-patch-id ref under VerdictRefPrefix.
	if err := s.Record(ctx, tip, Verdict{PatchID: pid, Clean: true, Round: 2}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	ref := VerdictRefPrefix + patchRefSlug(pid)
	if oid := runGitTest(t, dir, "rev-parse", "--verify", ref); oid == "" {
		t.Fatalf("expected ref %s to exist", ref)
	}
	got, ok, err = s.Recorded(ctx, pid)
	if err != nil || !ok || got.Round != 2 {
		t.Fatalf("per-patch ref Recorded = (%+v, %v, %v); want round 2", got, ok, err)
	}

	// Dangling symbolic verdict ref must return an error instead of falling back to legacy notes.
	runGitTest(t, dir, "symbolic-ref", ref, "refs/lanes-review/does-not-exist")
	if _, ok, err := s.Recorded(ctx, pid); err == nil || ok {
		t.Fatalf("dangling symref Recorded = (ok=%v, err=%v); want error", ok, err)
	}
}
