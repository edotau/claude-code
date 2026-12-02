package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/review"
)

func TestHasV2ReviewNotesDetectsVerdictRefs(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	head := run("rev-parse", "HEAD")

	ctx := context.Background()
	if hasV2ReviewNotes(ctx, dir) {
		t.Fatal("expected false before any review verdicts exist")
	}
	st := review.NewStore(dir)
	if err := st.Record(ctx, head, review.Verdict{PatchID: "abc123", Clean: true, Round: 1, CommitOID: head}); err != nil {
		t.Fatalf("record verdict: %v", err)
	}
	if !hasV2ReviewNotes(ctx, dir) {
		t.Fatal("expected true after recording refs/lanes-review/ verdict")
	}
}
