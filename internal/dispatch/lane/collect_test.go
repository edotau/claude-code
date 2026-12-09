package lane_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/gitx"
	"github.com/edotau/claude-code/internal/dispatch/lane"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "init")
	return dir, runGit(t, dir, "rev-parse", "HEAD")
}

func makePatch(t *testing.T, repo, base string, edits map[string]string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", "--detach", wt, base)
	defer runGit(t, repo, "worktree", "remove", "--force", wt)
	for rel, content := range edits {
		full := filepath.Join(wt, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	patch, err := gitx.DiffSince(context.Background(), wt, base)
	if err != nil {
		t.Fatalf("DiffSince: %v", err)
	}
	return patch
}

// Determinism under shuffled completion order: two runs with reversed input slice order yield identical git tree IDs.
func TestConsolidateDeterminismUnderShuffledCompletion(t *testing.T) {
	seed := map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n", "c.txt": "gamma\n"}
	repo1, base1 := initRepo(t, seed)
	repo2, base2 := initRepo(t, seed)

	pA1 := makePatch(t, repo1, base1, map[string]string{"a.txt": "alpha-1\n"})
	pB1 := makePatch(t, repo1, base1, map[string]string{"b.txt": "beta-1\n"})
	pC1 := makePatch(t, repo1, base1, map[string]string{"c.txt": "gamma-1\n"})

	leaves1 := []lane.CollectLeaf{
		{Index: 0, ID: ids.DispatchID("d-0"), Owns: []string{"a.txt"}, Base: base1, Patch: pA1, Status: status.ResultOK},
		{Index: 1, ID: ids.DispatchID("d-1"), Owns: []string{"b.txt"}, Base: base1, Patch: pB1, Status: status.ResultOK},
		{Index: 2, ID: ids.DispatchID("d-2"), Owns: []string{"c.txt"}, Base: base1, Patch: pC1, Status: status.ResultOK},
	}
	// Shuffled arrival order (2, 0, 1) on an identical second repo.
	leaves2 := []lane.CollectLeaf{
		{Index: 2, ID: ids.DispatchID("d-2"), Owns: []string{"c.txt"}, Base: base2, Patch: pC1, Status: status.ResultOK},
		{Index: 0, ID: ids.DispatchID("d-0"), Owns: []string{"a.txt"}, Base: base2, Patch: pA1, Status: status.ResultOK},
		{Index: 1, ID: ids.DispatchID("d-1"), Owns: []string{"b.txt"}, Base: base2, Patch: pB1, Status: status.ResultOK},
	}

	r1, err := lane.Consolidate(context.Background(), lane.CollectOptions{Dir: repo1}, leaves1)
	if err != nil || r1.Status != status.ResultOK {
		t.Fatalf("Consolidate run 1: status=%s err=%v", r1.Status, err)
	}
	r2, err := lane.Consolidate(context.Background(), lane.CollectOptions{Dir: repo2}, leaves2)
	if err != nil || r2.Status != status.ResultOK {
		t.Fatalf("Consolidate run 2: status=%s err=%v", r2.Status, err)
	}
	tree1 := runGit(t, repo1, "rev-parse", r1.Tip+"^{tree}")
	tree2 := runGit(t, repo2, "rev-parse", r2.Tip+"^{tree}")
	if tree1 != tree2 {
		t.Fatalf("tree ids differ across shuffled completion orders: %s vs %s", tree1, tree2)
	}
}

// D2: overlapping owns stops at plan time; more-specific glob beats directory prefix; outside-owns patch is rejected.
func TestConsolidateOwnsOverlapAndOutsideOwnsRejected(t *testing.T) {
	overlap := []lane.CollectLeaf{
		{Index: 0, ID: "d-0", Owns: []string{"pkg/"}},
		{Index: 1, ID: "d-1", Owns: []string{"pkg/"}},
	}
	if err := lane.CheckOwns(overlap); err == nil {
		t.Fatal("expected CheckOwns error for overlapping pkg/")
	}
	// More specific glob (pkg/*_test.go) is disjoint from pkg/ by specificity rule.
	specific := []lane.CollectLeaf{
		{Index: 0, ID: "d-0", Owns: []string{"pkg/"}},
		{Index: 1, ID: "d-1", Owns: []string{"pkg/*_test.go"}},
	}
	if err := lane.CheckOwns(specific); err != nil {
		t.Fatalf("CheckOwns should allow more-specific glob: %v", err)
	}

	repo, base := initRepo(t, map[string]string{"allowed.txt": "ok\n", "forbidden.txt": "stay\n"})
	badPatch := makePatch(t, repo, base, map[string]string{"forbidden.txt": "hijack\n"})
	res, err := lane.Consolidate(context.Background(), lane.CollectOptions{Dir: repo}, []lane.CollectLeaf{
		{Index: 0, ID: "d-0", Owns: []string{"allowed.txt"}, Base: base, Patch: badPatch, Status: status.ResultOK},
	})
	if err != nil {
		t.Fatalf("Consolidate err: %v", err)
	}
	if len(res.Leaves) != 1 || res.Leaves[0].Apply != status.ApplyRejected {
		t.Fatalf("expected ApplyRejected for outside-owns patch, got %+v", res.Leaves)
	}
}

// Real conflict gives typed MergeConflict, invokes Redispatch once on the new base, applies cleanly, and runs gates.
func TestConsolidateConflictRedispatchAndGate(t *testing.T) {
	repo, base := initRepo(t, map[string]string{"shared.txt": "line1\nline2\nline3\n"})
	p1Conflict := makePatch(t, repo, base, map[string]string{"shared.txt": "line1\nleaf-one\nline3\n"})
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("line1\ncollector-change\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "shared.txt")
	runGit(t, repo, "commit", "-m", "advance collector")

	redispatched := 0
	var gotConflict subagents.MergeConflict
	opts := lane.CollectOptions{
		Dir: repo, Lint: "true", Test: "true",
		Redispatch: func(_ context.Context, index int, conflict subagents.MergeConflict, newBase string) (lane.CollectLeaf, error) {
			redispatched++
			gotConflict = conflict
			fixed := makePatch(t, repo, newBase, map[string]string{"shared.txt": "line1\ncollector-change\nleaf-one-rebased\n"})
			return lane.CollectLeaf{
				Index: index, ID: "d-1-retry", Owns: []string{"shared.txt"},
				Base: newBase, Patch: fixed, Status: status.ResultOK,
			}, nil
		},
	}
	res, err := lane.Consolidate(context.Background(), opts, []lane.CollectLeaf{
		{Index: 0, ID: "d-1", Owns: []string{"shared.txt"}, Base: base, Patch: p1Conflict, Status: status.ResultOK},
	})
	if err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	if redispatched != 1 || gotConflict.ID != "d-1" || len(gotConflict.Files) == 0 || gotConflict.Files[0] != "shared.txt" {
		t.Fatalf("redispatched=%d conflict=%+v", redispatched, gotConflict)
	}
	if res.Status != status.ResultOK || res.Leaves[0].Apply != status.ApplyApplied || res.Leaves[0].Redispatch != "d-1-retry" {
		t.Fatalf("unexpected consolidation result: status=%s leaf=%+v", res.Status, res.Leaves[0])
	}
	if len(res.Gate) != 3 || res.Gate[1].Verdict != status.VerdictPass || res.Gate[2].Verdict != status.VerdictPass {
		t.Fatalf("expected format+lint+test gate checks with lint/test passing, got %+v", res.Gate)
	}
}
