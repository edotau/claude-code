package codegraph

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPartitionMinCut(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "area1/x/x.go", "package x\nfunc X() {}\n")
	writeTestFile(t, root, "area2/x/x2.go", "package x\nimport \"example.com/demo/area1/x\"\nfunc X2() { x.X() }\n")
	writeTestFile(t, root, "area1/y/y.go", "package y\nfunc Y() {}\n")
	writeTestFile(t, root, "area2/y/y2.go", "package y\nimport \"example.com/demo/area1/y\"\nfunc Y2() { y.Y() }\n")

	g := openTestGraph(t, root)
	ctx := context.Background()
	if _, err := g.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	files := []string{"area1/x/x.go", "area2/x/x2.go", "area1/y/y.go", "area2/y/y2.go"}
	res, err := g.Partition(ctx, files, PartitionOpts{MinParts: 2, MaxParts: 2, MaxPackages: 2})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if len(res.Parts) != 2 || res.CrossEdges != 0 || res.IntraEdges != 2 {
		t.Fatalf("Parts=%d Cross=%d Intra=%d, want 2/0/2 (%+v)", len(res.Parts), res.CrossEdges, res.IntraEdges, res.Parts)
	}
}

func TestPartitionHubDamping(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "shared/util/u.go", "package util\nfunc U() {}\n")

	files := []string{"shared/util/u.go"}
	for _, group := range []string{"alpha", "beta", "gamma"} {
		aRel := fmt.Sprintf("a/%s/a.go", group)
		bRel := fmt.Sprintf("b/%s/b.go", group)
		writeTestFile(t, root, aRel, fmt.Sprintf("package %s\nimport \"example.com/demo/shared/util\"\nfunc A() { util.U() }\n", group))
		writeTestFile(t, root, bRel, fmt.Sprintf("package %s\nimport (\n\t\"example.com/demo/shared/util\"\n\ta \"example.com/demo/a/%s\"\n)\nfunc B() { util.U(); a.A() }\n", group, group))
		files = append(files, aRel, bRel)
	}

	g := openTestGraph(t, root)
	ctx := context.Background()
	if _, err := g.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	res, err := g.Partition(ctx, files, PartitionOpts{MinParts: 3, MaxParts: 3, MaxPackages: 3, HubThreshold: 6})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if !slices.Contains(res.Hubs, "shared/util") {
		t.Fatalf("Hubs = %v, want shared/util", res.Hubs)
	}
	if res.NonHubCrossEdges != 0 {
		t.Fatalf("NonHubCrossEdges = %d, want 0 (parts=%+v)", res.NonHubCrossEdges, res.Parts)
	}
}

func seedCochangeGitRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "pkg/a/a.go", "package a\nfunc A() {}\n")
	writeTestFile(t, root, "pkg/b/b.go", "package b\nimport \"example.com/demo/pkg/a\"\nfunc B() { a.A() }\n")
	writeTestFile(t, root, "pkg/c/c.go", "package c\nimport \"example.com/demo/pkg/b\"\nfunc C() { b.B() }\n")
	writeTestFile(t, root, "docs/spec.md", "v1\n")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	for _, v := range []string{"v2", "v3"} {
		writeTestFile(t, root, "pkg/a/a.go", "package a\n// "+v+"\nfunc A() {}\n")
		writeTestFile(t, root, "docs/spec.md", v+"\n")
		runGit("add", "pkg/a/a.go", "docs/spec.md")
		runGit("commit", "-q", "-m", "cochange "+v)
	}
	return root
}

func TestBlastRadiusAndIndirectOverlaps(t *testing.T) {
	root := seedCochangeGitRepo(t)
	g := openTestGraph(t, root)
	ctx := context.Background()
	st, err := g.Sync(ctx)
	if err != nil || !st.CochangeUpdated {
		t.Fatalf("Sync = %+v, err=%v; want CochangeUpdated=true", st, err)
	}

	impacts, err := g.BlastRadius(ctx, []string{"pkg/a/a.go"}, 2)
	if err != nil {
		t.Fatalf("BlastRadius: %v", err)
	}
	assertImpacts(t, impacts, []Impact{
		{Path: "pkg/b/b.go", Depth: 1, Reason: "imports"},
		{Path: "pkg/c/c.go", Depth: 2, Reason: "imports"},
		{Path: "docs/spec.md", Depth: 1, Reason: "cochange"},
	})

	overlaps, err := g.IndirectOverlaps(ctx, []TaskOwns{
		{ID: "T1", Owns: []string{"pkg/a/a.go"}},
		{ID: "T2", Owns: []string{"pkg/b/b.go"}},
		{ID: "T3", Owns: []string{"pkg/c/c.go"}},
	}, 1)
	if err != nil {
		t.Fatalf("IndirectOverlaps: %v", err)
	}
	if len(overlaps) != 2 || overlaps[0].FromTask != "T1" || overlaps[0].ToTask != "T2" {
		t.Fatalf("overlaps = %+v, want T1->T2 and T2->T3", overlaps)
	}
}

func assertImpacts(t *testing.T, got, want []Impact) {
	t.Helper()
	byPath := map[string]Impact{}
	for _, im := range got {
		byPath[im.Path] = im
	}
	for _, w := range want {
		if im := byPath[w.Path]; im.Depth != w.Depth || im.Reason != w.Reason {
			t.Errorf("%s = %+v, want depth=%d reason=%s", w.Path, im, w.Depth, w.Reason)
		}
	}
}

func BenchmarkCodegraphPartition(b *testing.B) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		b.Fatal(err)
	}
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	ctx := context.Background()
	g, err := Open(ctx, root)
	if err != nil {
		b.Fatal(err)
	}
	defer g.Close()
	if _, err := g.Sync(ctx); err != nil {
		b.Fatal(err)
	}
	all, err := repoFiles(ctx, root)
	if err != nil {
		b.Fatal(err)
	}
	var internal []string
	for _, f := range all {
		if strings.HasPrefix(f, "internal/") {
			internal = append(internal, f)
		}
	}
	b.ResetTimer()
	for range b.N {
		if _, err := g.Partition(ctx, internal, PartitionOpts{IsolateHubs: true}); err != nil {
			b.Fatal(err)
		}
	}
}

func seedHubAssetRepo(t *testing.T) (string, []string) {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "shared/util/u.go", "package util\nfunc U() {}\n")
	writeTestFile(t, root, "assets/embed.go", "package assets\n")
	files := []string{"shared/util/u.go", "assets/embed.go"}
	for i := range 20 {
		rel := fmt.Sprintf("assets/t%02d/prompt.tmpl", i)
		writeTestFile(t, root, rel, "hello\n")
		files = append(files, rel)
	}
	for _, group := range []string{"alpha", "beta", "gamma"} {
		aRel := fmt.Sprintf("svc/%s/core/a.go", group)
		bRel := fmt.Sprintf("svc/%s/api/b.go", group)
		writeTestFile(t, root, aRel, "package core\nimport \"example.com/demo/shared/util\"\nfunc A() { util.U() }\n")
		writeTestFile(t, root, bRel, fmt.Sprintf("package api\nimport (\n\t\"example.com/demo/shared/util\"\n\t\"example.com/demo/svc/%s/core\"\n)\nfunc B() { util.U(); core.A() }\n", group))
		files = append(files, aRel, bRel)
	}
	return root, files
}

func TestPartitionCollapseNonCodeDirsAndHubWaves(t *testing.T) {
	root, files := seedHubAssetRepo(t)
	g := openTestGraph(t, root)
	ctx := context.Background()
	if _, err := g.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	res, err := g.Partition(ctx, files, PartitionOpts{MinParts: 3, MaxParts: 5, MaxPackages: 4, HubThreshold: 6, IsolateHubs: true})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	assertHubWaveParts(t, res)
}

func assertHubWaveParts(t *testing.T, res CutResult) {
	t.Helper()
	if len(res.Parts) < 2 || !res.Parts[0].IsHub || res.Parts[0].Wave != 1 || res.Parts[0].Root != "shared/util" {
		t.Fatalf("expected Wave-1 hub part for shared/util first, got %+v", res.Parts)
	}
	if len(res.Parts[0].Callers) != 6 || res.NonHubCrossEdges != 0 {
		t.Fatalf("callers=%v nonHubCross=%d, want 6 callers and 0 non-hub cross", res.Parts[0].Callers, res.NonHubCrossEdges)
	}
	type waveRoot struct {
		wave int
		root string
	}
	seenRoots := map[waveRoot]bool{}
	for _, p := range res.Parts {
		key := waveRoot{p.Wave, p.Root}
		if seenRoots[key] || (!p.IsHub && p.Wave != 2) {
			t.Fatalf("invalid part %+v (seen=%v)", p, seenRoots[key])
		}
		seenRoots[key] = true
	}
}
