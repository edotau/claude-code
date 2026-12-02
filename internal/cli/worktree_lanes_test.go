package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

func TestHasLaneReviewNotesDetectsVerdictRefs(t *testing.T) {
	t.Parallel()
	dir := hosttest.Repo(t)
	head := strings.TrimSpace(hosttest.In(t, dir, "rev-parse", "HEAD"))

	ctx := context.Background()
	if hasLaneReviewNotes(ctx, dir) {
		t.Fatal("expected false before any review verdicts exist")
	}
	st := review.NewStore(dir)
	if err := st.Record(ctx, head, review.Verdict{PatchID: "abc123", Clean: true, Round: 1, CommitOID: head}); err != nil {
		t.Fatalf("record verdict: %v", err)
	}
	if !hasLaneReviewNotes(ctx, dir) {
		t.Fatal("expected true after recording refs/lanes-review/ verdict")
	}
}

func TestLaneEnqueueFailedPersistedRecoveryIsNotQueuedOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKTREE_ROOT", filepath.Join(dir, "wt"))
	mainDir := hosttest.RepoAt(t, filepath.Join(dir, "repo"))
	store, err := lane.OpenStore(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := store.Create(ctx, lane.CreateOptions{Name: "bad", SyncSeed: true})
	if err != nil {
		t.Fatal(err)
	}
	tip := gitOut(t, res.Path, "rev-parse", "HEAD")
	raw, _ := json.Marshal(refs.EjectionReceipt{Lane: "bad", TipOID: tip, Conflict: true, ResolverDir: res.Path, Reason: "merge conflict"})
	cmd := exec.Command("git", "-C", mainDir, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(string(raw))
	oid, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	gitOut(t, mainDir, "update-ref", refs.EjectedRef("bad"), strings.TrimSpace(string(oid)))
	cfg := train.Config{MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir}
	_, ejected, queuedOnly, err := laneEnqueue(ctx, store, cfg, "bad", "claude")
	if err != nil {
		t.Fatalf("laneEnqueue: %v", err)
	}
	if queuedOnly || len(ejected) != 1 || !strings.Contains(ejected[0].Reason, "conflict resolution:") {
		t.Fatalf("got queuedOnly=%v ejected=%+v, want queuedOnly=false with resolution error", queuedOnly, ejected)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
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
