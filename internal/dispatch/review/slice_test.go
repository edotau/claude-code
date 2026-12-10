package review_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/dispatch/gitx"
	"github.com/edotau/claude-code/internal/dispatch/review"
)

func TestShardGroupingAndSplitting(t *testing.T) {
	diffs := []gitx.FileDiff{
		{
			OldPath: "b/item.go", NewPath: "b/item.go", Status: "M", Added: 1,
			Hunks: []gitx.Hunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 2, Header: "@@ -1,1 +1,2 @@", Lines: []string{" a", "+b"}}},
		},
		{
			OldPath: "a/big.go", NewPath: "a/big.go", Status: "M", Added: 3,
			Hunks: []gitx.Hunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 4, Header: "@@ -1,1 +1,4 @@",
				Lines: []string{" keep", "+" + strings.Repeat("x", 60), "+" + strings.Repeat("y", 60), "+" + strings.Repeat("z", 60)}}},
		},
	}
	whole := review.Shard(diffs, 4096)
	if len(whole) != 1 || !slices.Equal(whole[0].Dirs, []string{"a", "b"}) {
		t.Fatalf("large-budget Shard = %+v", whole)
	}
	split := review.Shard(diffs, 220)
	if len(split) < 2 {
		t.Fatalf("tight-budget Shard did not split: len=%d", len(split))
	}
	totalAdded := 0
	for _, s := range split {
		for _, f := range s.Files {
			totalAdded += f.Added
		}
	}
	if totalAdded != 4 {
		t.Fatalf("split total Added = %d; want 4", totalAdded)
	}
}

type stubQuerier struct{}

func (stubQuerier) Query(_ context.Context, q graph.Query) (graph.Result, error) {
	if q.Op == graph.OpImpact {
		return graph.Result{
			Snapshot: graph.Snapshot{Module: "example.com/mod"},
			Hits:     []graph.Hit{{From: graph.NodeID("file:pkg/a.go"), Depth: 1, Via: graph.EdgeCalls, Tier: graph.TierExact}},
		}, nil
	}
	return graph.Result{Check: &graph.CheckReport{Complete: false}}, nil
}

func initDiffRepo(t *testing.T) (string, string, string) {
	t.Helper()
	for _, entry := range os.Environ() {
		if k, v, _ := strings.Cut(entry, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, v)
			_ = os.Unsetenv(k)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ATTR_NOSYSTEM", "1")
	repo := filepath.Join(root, "repo")
	run := func(dir string, args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(root, "init", "--quiet", "--initial-branch=main", "--template=", repo)
	run(repo, "config", "user.name", "Tester")
	run(repo, "config", "user.email", "tester@example.invalid")
	file := filepath.Join(repo, "pkg", "a.go")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(file, []byte("package pkg\n"), 0o600)
	run(repo, "add", "pkg/a.go")
	run(repo, "commit", "--quiet", "-m", "base")
	base := run(repo, "rev-parse", "HEAD")
	_ = os.WriteFile(file, []byte("package pkg\n\nfunc F() {}\n"), 0o600)
	run(repo, "add", "pkg/a.go")
	run(repo, "commit", "--quiet", "-m", "head")
	return repo, base, run(repo, "rev-parse", "HEAD")
}

func TestCollectPatchIDAndBuildContext(t *testing.T) {
	repo, base, head := initDiffRepo(t)
	if _, err := review.Collect(t.Context(), repo, "-bad", head); err == nil {
		t.Fatal("Collect accepted option-like revision")
	}
	id, err := gitx.PatchID(t.Context(), repo, base, head)
	if err != nil || len(id) < 40 {
		t.Fatalf("PatchID = %q, %v", id, err)
	}
	if _, err := review.BuildContext(t.Context(), nil, repo, base, head); err == nil {
		t.Fatal("BuildContext accepted nil querier")
	}
	ctx, err := review.BuildContext(t.Context(), stubQuerier{}, repo, base, head)
	if err != nil || len(ctx.Files) != 1 || len(ctx.Files[0].Callers) != 1 || len(ctx.Notes) == 0 {
		t.Fatalf("BuildContext = %+v, %v", ctx, err)
	}
}
