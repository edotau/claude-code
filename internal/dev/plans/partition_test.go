package plans

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// partitionTree writes one Go file per name ("a/x.go") under a fresh root.
func partitionTree(t *testing.T, files ...string) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestPartitionOneDirectoryIsDirect(t *testing.T) {
	root := partitionTree(t, "a/1.go", "a/2.go", "a/3.go", "a/4.go", "a/5.go", "a/6.go", "a/7.go")
	res, err := Partition(root, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "direct" || res.Counts.Files != 7 || len(res.Partitions) != 1 {
		t.Errorf("seven files in one package: %+v, want direct with one partition", res)
	}
}

func TestPartitionSwarmRendersRequestedDirectories(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/y.go", "b/z.go", "c/w.go")
	res, err := Partition(root, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Render()
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "swarm" || len(res.Partitions) != 3 || !strings.Contains(text, "owns: ./a\n") {
		t.Errorf("three packages: mode %q, %d partitions, rendered:\n%s\nwant swarm, 3, each owning its directory",
			res.Mode, len(res.Partitions), text)
	}
}

func TestPartitionNamedFilesNeverWidenToDirectories(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/y.go", "b/z.go", "c/w.go")
	res, err := Partition(root, []string{"a/x.go", "b/z.go", "c/w.go"})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Render()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "owns: ./a/x.go\n") || strings.Contains(text, "owns: ./a\n") {
		t.Errorf("rendered:\n%s\nwant a/x.go owned as a file: a/y.go was not asked for", text)
	}
}

func TestPartitionCapsAtFiveDisjointPartitions(t *testing.T) {
	root := partitionTree(t, "a/1.go", "b/1.go", "c/1.go", "d/1.go", "e/1.go", "f/1.go", "g/1.go", "g/2.go")
	res, err := Partition(root, []string{"a", "b", "c", "d", "e", "f", "g"})
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{}
	for _, p := range res.Partitions {
		for _, f := range p.Owns {
			if owned[f] {
				t.Errorf("%s is owned by two partitions", f)
			}
			owned[f] = true
		}
	}
	if len(res.Partitions) > 5 || len(owned) != 8 {
		t.Errorf("%d partitions owning %d files, want at most 5 owning all 8", len(res.Partitions), len(owned))
	}
}

func TestPartitionRefusesPathsOutsideTheRepo(t *testing.T) {
	root := partitionTree(t, "a/x.go")
	for _, in := range [][]string{nil, {"../x"}, {"/etc"}, {"missing"}} {
		if _, err := Partition(root, in); err == nil {
			t.Errorf("Partition(%v) was accepted", in)
		}
	}
}

func TestPartitionKeepsDotfilesButNotOSJunk(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/.DS_Store", "a/.env.example", "b/y.go")
	res, err := Partition(root, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Files != 3 {
		t.Errorf("files = %d, want 3 (x.go, .env.example, y.go)", res.Counts.Files)
	}
	for _, p := range res.Partitions {
		if slices.Contains(p.Owns, "a/.DS_Store") {
			t.Errorf("OS junk in owns: %v", p.Owns)
		}
	}
}

func TestPartitionLargeSplitsIntoChunksOfAtMostFifteenPackages(t *testing.T) {
	var files []string
	for _, d := range []string{"a", "b", "c"} {
		for i := range 20 {
			files = append(files, fmt.Sprintf("%s/p%02d/x.go", d, i))
		}
	}
	res, err := Partition(partitionTree(t, files...), []string{"a", "b", "c"}) // errors when owns overlap
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, p := range res.Partitions {
		total += len(p.Owns)
		if n := partitionCounts(p.Owns).Packages; n > partitionLargeLimit {
			t.Errorf("chunk %s covers %d packages, want at most %d", p.Root, n, partitionLargeLimit)
		}
	}
	if !res.Large || res.Chunks != len(res.Partitions) || total != 60 || res.Chunks > 4+3 { // at most ceil(60/15) plus one per parent
		t.Errorf("large=%v chunks=%d files=%d, want a large result split into disjoint chunks of all 60 files", res.Large, res.Chunks, total)
	}
}

func TestPartitionWithWavesRoundsUp(t *testing.T) {
	if w := (PartitionResult{Mode: "swarm", Chunks: 9}).WithWaves(4).Waves; w != 3 {
		t.Errorf("waves = %d for 9 chunks at size 4, want 3", w)
	}
}

func TestPartitionIncludesSubmoduleFiles(t *testing.T) {
	root := partitionTree(t, "a/x.go")
	inner := filepath.Join(root, "sub")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "m.go"), []byte("package m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", append([]string{"-C", dir}, full...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(inner, ".gitignore"), []byte("gen/\n.DS_Store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(inner, "init", "-q")
	git(inner, "add", ".")
	git(inner, "commit", "-q", "-m", "m")
	git(root, "init", "-q")
	git(root, "add", ".")
	for _, junk := range []string{"gen/g.go", ".DS_Store"} { // ignored by the submodule's own .gitignore
		if err := os.MkdirAll(filepath.Join(inner, filepath.Dir(junk)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inner, junk), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Partition(root, []string{"a", "sub"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Files != 3 { // x.go, m.go and the submodule's .gitignore
		t.Errorf("files = %d, want 3 without the submodule's ignored files", res.Counts.Files)
	}
}

func TestPartitionKeepsExplicitIgnoredFile(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/gen.go", "b/y.go")
	for name, body := range map[string]string{".gitignore": "a/gen.go\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	res, err := Partition(root, []string{"a/gen.go", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Files != 2 {
		t.Errorf("files = %d, want 2: the named ignored file and b/y.go", res.Counts.Files)
	}
}

func TestPartitionCountsMultiLanguagePackagesAndSkipsBuildAndTestDirs(t *testing.T) {
	root := partitionTree(t,
		"py/app.py", "py/test_app.py",
		"web/index.tsx", "web/index.spec.tsx",
		"schema/user.proto",
		"tests/helper.py",
		"dist/bundle.js",
		"docs/guide.md",
	)
	res, err := Partition(root, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Packages != 3 {
		t.Errorf("packages = %d, want 3 (py, web, schema); counts=%+v", res.Counts.Packages, res.Counts)
	}
	for _, p := range res.Partitions {
		if slices.Contains(p.Owns, "dist/bundle.js") {
			t.Errorf("dist/ file was not skipped: %v", p.Owns)
		}
	}
}

func TestPartitionGraphCutsCoupledCrossDirClusters(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	files := map[string]string{
		"go.mod":        "module example.com/demo\n\ngo 1.24\n",
		"d1/a/a.go":     "package a\nfunc A() {}\n",
		"d2/a/a2.go":    "package a2\nimport \"example.com/demo/d1/a\"\nfunc UseA() { a.A() }\n",
		"d1/b/b.go":     "package b\nfunc B() {}\n",
		"d2/b/b2.go":    "package b2\nimport \"example.com/demo/d1/b\"\nfunc UseB() { b.B() }\n",
		"d1/c/c.go":     "package c\nfunc C() {}\n",
		"d2/c/c2.go":    "package c2\nimport \"example.com/demo/d1/c\"\nfunc UseC() { c.C() }\n",
		"d1/d/d.go":     "package d\nfunc D() {}\n",
		"d2/d/d2.go":    "package d2\nimport \"example.com/demo/d1/d\"\nfunc UseD() { d.D() }\n",
		"d1/e/e.go":     "package e\nfunc E() {}\n",
		"d2/e/e2.go":    "package e2\nimport \"example.com/demo/d1/e\"\nfunc UseE() { e.E() }\n",
		"d1/a/extra.go": "package a\nimport \"os\"\nfunc Write() { _ = os.MkdirAll(\"x\", 0o755) }\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := Partition(root, []string{"d1", "d2"})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if res.Mode != "swarm" || res.Graph == nil {
		t.Fatalf("mode=%q graph=%+v, want swarm with Graph metrics", res.Mode, res.Graph)
	}
	if res.Graph.CrossEdges != 0 || res.Graph.IntraEdges != 5 {
		t.Fatalf("graph=%+v, want 0 cross edges and 5 intra edges; parts=%+v", res.Graph, res.Partitions)
	}
	if len(res.SubtreeIdx) == 0 {
		t.Fatalf("expected codegraph SubtreeIdx entries")
	}
	byDir, err := PartitionByDir(root, []string{"d1", "d2"})
	if err != nil || byDir.Graph != nil {
		t.Fatalf("PartitionByDir = %+v, err=%v; want nil Graph", byDir.Graph, err)
	}
}

func TestPartitionRenderHubWaves(t *testing.T) {
	res := PartitionResult{
		Mode: "swarm",
		dirs: []string{"."},
		Partitions: []WorkPartition{
			{Root: "shared/util", FileCount: 1, Owns: []string{"shared/util/u.go"}, Wave: 1, IsHub: true},
			{Root: "svc/a", FileCount: 1, Owns: []string{"svc/a/a.go"}, Wave: 2},
			{Root: "svc/b", FileCount: 1, Owns: []string{"svc/b/b.go"}, Wave: 2},
		},
	}
	text, err := res.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{"Phase 1.1 — shared/util (foundation hub)", "Phase 2.1 — svc/a", "Blocked by: 1.1", "Phase 2.2 — svc/b"} {
		if !strings.Contains(text, want) {
			t.Errorf("Render missing %q:\n%s", want, text)
		}
	}
}

func TestPartitionPlanGraphSerializesAndGroupsIndirectOverlap(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/demo\n\ngo 1.24\n")
	write("pkg/a/a.go", "package a\nfunc Do() {}\n")
	write("pkg/b/b.go", "package b\nimport \"example.com/demo/pkg/a\"\nfunc Run() { a.Do() }\n")
	planPath := filepath.Join(root, "plan.md")
	write("plan.md", `# Plan: demo

## Tasks

- [ ] Phase 1.1 — Change pkg/a — owns: pkg/a/a.go
- [ ] Phase 1.2 — Change pkg/b — owns: pkg/b/b.go
`)
	got, err := PartitionPlanGraph(planPath, root, PlanPartitionOpts{})
	if err != nil {
		t.Fatalf("PartitionPlanGraph: %v", err)
	}
	if len(got.Indirect) != 1 || got.Indirect[0].FromTask != "Phase 1.1" || got.Indirect[0].ToTask != "Phase 1.2" {
		t.Fatalf("Indirect = %+v, want Phase 1.1 -> Phase 1.2", got.Indirect)
	}
	if len(got.Waves) != 2 || !slices.Equal(got.Waves[0], []string{"Phase 1.1"}) || !slices.Equal(got.Waves[1], []string{"Phase 1.2"}) {
		t.Fatalf("Waves = %v, want [[Phase 1.1] [Phase 1.2]] (serialized by indirect overlap)", got.Waves)
	}
	grouped, err := PartitionPlanGraph(planPath, root, PlanPartitionOpts{GroupIndirect: true})
	if err != nil {
		t.Fatalf("PartitionPlanGraph(GroupIndirect): %v", err)
	}
	if len(grouped.Lanes) != 1 || len(grouped.Lanes[0].Tasks) != 2 {
		t.Fatalf("GroupIndirect Lanes = %+v, want 1 merged lane with 2 tasks", grouped.Lanes)
	}
}

func BenchmarkPlanPartitionInternal(b *testing.B) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		b.Fatal(err)
	}
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Run("by-dir-warm", func(b *testing.B) {
		if _, err := PartitionByDir(root, []string{"internal"}); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for range b.N {
			if _, err := PartitionByDir(root, []string{"internal"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("graph-warm", func(b *testing.B) {
		if _, err := Partition(root, []string{"internal"}); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for range b.N {
			if _, err := Partition(root, []string{"internal"}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
