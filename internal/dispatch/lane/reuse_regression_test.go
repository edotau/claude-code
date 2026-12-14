//go:build regression

package lane_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

func commitFile(t *testing.T, dir, rel, content, msg string) string {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", rel}, {"commit", "-q", "-m", msg}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	oid, err := gitx.RevParse(t.Context(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return oid
}

func TestSyncTargetCollectorFastForwardRegression(t *testing.T) {
	ctx := t.Context()
	root, repo := initManagerRepo(t)
	commitFile(t, repo, "seed.txt", "seed\n", "seed")

	col, err := lane.Create(ctx, lane.CreateOpts{
		Repo: repo, Slug: "plan-collector", Target: "main", Root: filepath.Join(root, "wt"), Role: subagents.LaneCollector,
	})
	if err != nil {
		t.Fatalf("create collector: %v", err)
	}
	m1 := commitFile(t, repo, "m1.txt", "m1\n", "m1")
	res, err := lane.SyncTarget(ctx, repo, col, "main")
	if err != nil || res.Action != "fast_forwarded" || res.AfterOID != m1 {
		t.Fatalf("fast-forward sync = %+v, err=%v; want fast_forwarded to %s", res, err, m1)
	}

	task1 := commitFile(t, col.Path, "task1.txt", "task1\n", "task1")
	m2 := commitFile(t, repo, "m2.txt", "m2\n", "m2")
	res, err = lane.SyncTarget(ctx, repo, col, "main")
	if err != nil || res.Action != "merged_target" {
		t.Fatalf("merged sync = %+v, err=%v; want merged_target", res, err)
	}
	assertSyncedAncestry(t, repo, task1, m2, res.AfterOID)

	commitFile(t, repo, "task1.txt", "conflict-from-main\n", "conflict")
	before := res.AfterOID
	res, err = lane.SyncTarget(ctx, repo, col, "main")
	if err != nil || res.Action != "conflict_deferred" || res.AfterOID != before {
		t.Fatalf("conflict sync = %+v, err=%v; want conflict_deferred at %s", res, err, before)
	}
	if !slices.Contains(res.ConflictedFiles, "task1.txt") {
		t.Fatalf("conflicted files = %v, want task1.txt", res.ConflictedFiles)
	}
}

func assertSyncedAncestry(t *testing.T, repo, task1, targetTip, collectorTip string) {
	t.Helper()
	ctx := t.Context()
	okTask, err := gitx.IsAncestor(ctx, repo, task1, collectorTip)
	if err != nil || !okTask {
		t.Fatalf("task commit %s lost from collector %s (err=%v)", task1, collectorTip, err)
	}
	okTarget, err := gitx.IsAncestor(ctx, repo, targetTip, collectorTip)
	if err != nil || !okTarget {
		t.Fatalf("target %s not ancestor of collector %s (err=%v)", targetTip, collectorTip, err)
	}
	mb, err := gitx.MergeBase(ctx, repo, targetTip, collectorTip)
	if err != nil || mb != targetTip {
		t.Fatalf("merge-base = %s, err=%v; want %s", mb, err, targetTip)
	}
}
