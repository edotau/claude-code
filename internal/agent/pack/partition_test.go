package pack

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestBuildPartitionPlanDirect(t *testing.T) {
	small := t.TempDir()
	writeFixture(t, small, "a/main.go", "package a\nfunc Main() {}\n")
	writeFixture(t, small, "a/main_test.go", "package a\nfunc TestX() {}\n")
	plan, err := BuildPartitionPlan(context.Background(), small, nil, PartitionOptions{})
	if err != nil || plan.Strategy != StrategyDirect || plan.Workers != 1 || len(plan.Partitions[0].Files) != 1 {
		t.Fatalf("direct plan = %+v err=%v", plan, err)
	}
}

func TestBuildPartitionPlanSwarmFallback(t *testing.T) {
	big := t.TempDir()
	writeFixture(t, big, ".egmignore", "ignored/\n")
	writeFixture(t, big, "ignored/skip.go", "package ignored\nfunc Skip() {}\n")
	for i := range 7 {
		body := fmt.Sprintf("package p%d\n%s", i, strings.Repeat("// line\n", (i+1)*10))
		writeFixture(t, big, fmt.Sprintf("svc%d/sub/code.go", i), body)
	}
	swarm, err := BuildPartitionPlan(context.Background(), big, nil, PartitionOptions{})
	if err != nil || swarm.Strategy != StrategySwarm || swarm.Workers != 5 {
		t.Fatalf("swarm plan = strategy=%q workers=%d pruned=%d err=%v", swarm.Strategy, swarm.Workers, swarm.PrunedDirs, err)
	}
	if !swarm.Partitions[4].Fallback || len(swarm.Partitions[4].Roots) != 3 {
		t.Fatalf("fallback partition = %+v", swarm.Partitions[4])
	}
	for _, p := range swarm.Partitions {
		for _, f := range p.Files {
			if strings.HasPrefix(f, "ignored/") {
				t.Fatalf(".egmignore failed to exclude %s", f)
			}
		}
	}
}

func TestGoASTChunkingPreservesDeclarationsAndMetadata(t *testing.T) {
	root := t.TempDir()
	src := "package sample\n\nimport \"fmt\"\n\nfunc Alpha() {\n" +
		strings.Repeat("\tfmt.Println(\"a\")\n", 12) + "}\n\nfunc Beta() {\n" +
		strings.Repeat("\tfmt.Println(\"b\")\n", 12) + "}\n"
	writeFixture(t, root, "pkg/sample.go", src)
	plan, err := BuildPartitionPlan(context.Background(), root, nil, PartitionOptions{TargetLines: 20})
	if err != nil || len(plan.Partitions) != 1 || len(plan.Partitions[0].Chunks) < 2 {
		t.Fatalf("chunks = %+v err=%v", plan, err)
	}
	c0 := plan.Partitions[0].Chunks[0]
	if len(c0.Files) != 1 || len(c0.Files[0].Imports) != 1 || len(c0.Files[0].Symbols) != 2 {
		t.Fatalf("chunk metadata missing imports/symbols: %+v", c0.Files)
	}
	if c0.Spans[0].EndLine >= plan.Partitions[0].Chunks[1].Spans[0].StartLine {
		t.Fatalf("overlapping spans: %+v vs %+v", c0.Spans, plan.Partitions[0].Chunks[1].Spans)
	}
}
