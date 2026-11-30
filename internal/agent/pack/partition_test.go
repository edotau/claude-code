package pack

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/plans"
)

func writeFixture(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func chunkPlan(t *testing.T, root string, target int) PartitionPlan {
	t.Helper()
	res, err := plans.Partition(root, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := ChunkPlan(root, res, target)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestChunkPlanDirect(t *testing.T) {
	small := t.TempDir()
	writeFixture(t, small, "a/main.go", "package a\nfunc Main() {}\n")
	writeFixture(t, small, "a/main_test.go", "package a\nfunc TestX() {}\n")
	plan := chunkPlan(t, small, 0)
	if plan.Strategy != "direct" || plan.Workers != 1 || !slices.Equal(plan.Partitions[0].Files, []string{"a/main.go"}) {
		t.Fatalf("direct plan = %+v", plan)
	}
}

// A swarm's owns stay disjoint: no partition owns a path at or under another's.
func TestChunkPlanSwarmOwnsDisjoint(t *testing.T) {
	big := t.TempDir()
	for i := range 7 {
		body := fmt.Sprintf("package p%d\n%s", i, strings.Repeat("// line\n", (i+1)*10))
		writeFixture(t, big, fmt.Sprintf("svc%d/sub/code.go", i), body)
	}
	swarm := chunkPlan(t, big, 0)
	if swarm.Strategy != "swarm" || swarm.Workers != 5 {
		t.Fatalf("swarm plan = strategy=%q workers=%d", swarm.Strategy, swarm.Workers)
	}
	var all []string
	files := 0
	for _, p := range swarm.Partitions {
		all, files = append(all, p.Owns...), files+len(p.Files)
	}
	for i, a := range all {
		for _, b := range all[i+1:] {
			if plans.OwnsOverlap(a, b) {
				t.Fatalf("overlapping owns %q and %q in %v", a, b, all)
			}
		}
	}
	if files != 7 {
		t.Fatalf("chunked %d files, want 7", files)
	}
}

func TestGoASTChunkingPreservesDeclarationsAndMetadata(t *testing.T) {
	root := t.TempDir()
	src := "package sample\n\nimport \"fmt\"\n\nfunc Alpha() {\n" +
		strings.Repeat("\tfmt.Println(\"a\")\n", 12) + "}\n\nfunc Beta() {\n" +
		strings.Repeat("\tfmt.Println(\"b\")\n", 12) + "}\n"
	writeFixture(t, root, "pkg/sample.go", src)
	plan := chunkPlan(t, root, 20)
	if len(plan.Partitions) != 1 || len(plan.Partitions[0].Chunks) < 2 {
		t.Fatalf("chunks = %+v", plan)
	}
	c0 := plan.Partitions[0].Chunks[0]
	if len(c0.Files) != 1 || len(c0.Files[0].Imports) != 1 || len(c0.Files[0].Symbols) != 2 {
		t.Fatalf("chunk metadata missing imports/symbols: %+v", c0.Files)
	}
	if c0.Spans[0].EndLine >= plan.Partitions[0].Chunks[1].Spans[0].StartLine {
		t.Fatalf("overlapping spans: %+v vs %+v", c0.Spans, plan.Partitions[0].Chunks[1].Spans)
	}
}
