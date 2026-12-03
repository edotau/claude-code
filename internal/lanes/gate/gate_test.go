package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/pool"
	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
)

func TestSingleflightDeduplicatesAndIsolatesCancel(t *testing.T) {
	var sf singleflight[int]
	calls := 0
	v, err := sf.doCtx(context.Background(), "k1", func() (int, error) {
		calls++
		return 42, nil
	})
	if err != nil || v != 42 || calls != 1 {
		t.Fatalf("unexpected singleflight result: v=%d err=%v calls=%d", v, err, calls)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := sf.doCtx(ctx1, "k2", func() (int, error) {
			close(started)
			<-release
			return 99, nil
		})
		err1Ch <- err
	}()
	<-started
	res2Ch := make(chan int, 1)
	err2Ch := make(chan error, 1)
	go func() {
		val, err := sf.doCtx(context.Background(), "k2", func() (int, error) {
			return -1, nil
		})
		res2Ch <- val
		err2Ch <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel1()
	if err := <-err1Ch; err != context.Canceled {
		t.Fatalf("expected caller 1 Canceled, got %v", err)
	}
	close(release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("expected caller 2 success, got %v", err)
	}
	if got := <-res2Ch; got != 99 {
		t.Fatalf("expected caller 2 value 99, got %d", got)
	}
}

func TestStampKeyAndRoundTrip(t *testing.T) {
	k1 := StampKey("treeA", []string{"imp2", "imp1", "imp1"}, "go1.24", "-trimpath -buildvcs=false")
	k2 := StampKey("treeA", []string{"imp1", "imp2"}, "go1.24", "-trimpath -buildvcs=false")
	if k1 == "" || k1 != k2 {
		t.Fatalf("expected deterministic StampKey, got %q vs %q", k1, k2)
	}
	k3 := StampKey("treeB", []string{"imp1", "imp2"}, "go1.24", "-trimpath -buildvcs=false")
	if k1 == k3 {
		t.Fatal("expected distinct StampKey for different pkgTreeOID")
	}

	commonGit := t.TempDir()
	g := New(t.TempDir(), commonGit)
	st := Stamp{Key: k1, Passed: true, Duration: 120 * time.Millisecond, At: time.Now().UTC().Truncate(time.Second)}
	if err := g.writeStamp(st); err != nil {
		t.Fatalf("writeStamp failed: %v", err)
	}
	got, ok := g.readStamp(k1)
	if !ok || !got.Passed || got.Duration != st.Duration || got.Key != k1 {
		t.Fatalf("readStamp mismatch: ok=%v got=%+v want=%+v", ok, got, st)
	}
}

func TestScopeAndRunGoRepo(t *testing.T) {
	repoDir, baseOID, commitOID := initGoRepoWithTwoPkgs(t)
	g := New(repoDir, filepath.Join(repoDir, ".git"))
	ctx := context.Background()

	sc, err := g.Scope(ctx, repoDir, baseOID, commitOID)
	if err != nil || sc.Full || !slices.Equal(sc.Packages, []string{"./pkg/a", "./pkg/b"}) {
		t.Fatalf("unexpected ScopeResult: %+v err=%v", sc, err)
	}

	slot := &pool.Slot{ID: 0, Dir: repoDir, Budget: 2}
	res1 := g.Run(ctx, slot, RunOptions{BaseOID: baseOID, CommitOID: commitOID})
	assertRunTimingsCached(t, res1, false)

	res2 := g.Run(ctx, slot, RunOptions{BaseOID: baseOID, CommitOID: commitOID})
	assertRunTimingsCached(t, res2, true)
}

func assertRunTimingsCached(t *testing.T, res Result, wantCached bool) {
	t.Helper()
	if !res.Passed || len(res.Timings) != 2 {
		t.Fatalf("unexpected Run result: %+v", res)
	}
	for _, tm := range res.Timings {
		if tm.Cached != wantCached {
			t.Fatalf("expected Cached=%v, got %+v", wantCached, tm)
		}
	}
}

func TestScopeTestdataAndFullTriggers(t *testing.T) {
	repoDir, baseOID, _ := initGoRepoWithTwoPkgs(t)
	ctx := context.Background()
	g := New(repoDir, filepath.Join(repoDir, ".git"))

	tdFile := filepath.Join(repoDir, "pkg", "a", "testdata", "golden.json")
	if err := os.MkdirAll(filepath.Dir(tdFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tdFile, []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tdCommit := commitAll(t, repoDir, "add testdata")
	sc, err := g.Scope(ctx, repoDir, baseOID, tdCommit)
	if err != nil || sc.Full || !slices.Equal(sc.Packages, []string{"./pkg/a", "./pkg/b"}) {
		t.Fatalf("expected testdata change to scope to a and b, got %+v err=%v", sc, err)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("all:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fullCommit := commitAll(t, repoDir, "touch makefile")
	scFull, err := g.Scope(ctx, repoDir, tdCommit, fullCommit)
	if err != nil || !scFull.Full {
		t.Fatalf("expected Full=true for unowned non-doc file, got %+v err=%v", scFull, err)
	}
}

func TestSlowPackageContendedRetimeAndFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	g := New(dir, dir)
	slot := &pool.Slot{ID: 0, Dir: dir, Budget: 1}
	res := g.Run(context.Background(), slot, RunOptions{CustomCmd: "echo custom-ok"})
	if !res.Passed || res.Output != "custom-ok" {
		t.Fatalf("expected CustomCmd pass, got %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := g.retimeSolo(ctx, dir, nil, "./pkg/a"); err != context.Canceled {
		t.Fatalf("expected retimeSolo to return Canceled, got %v", err)
	}
}

func TestParseGoTestJSONExplicitPassAndNoise(t *testing.T) {
	raw := strings.Join([]string{
		"# example.com/m/pkg/fail [build failed]",
		`{"Action":"pass","Package":"example.com/m/pkg/a","Elapsed":0.1}`,
		`{"Action":"skip","Package":"example.com/m/pkg/skip","Elapsed":0.0}`,
	}, "\n")
	graph := &PkgGraph{Packages: map[string]PkgInfo{
		"example.com/m/pkg/a":    {ImportPath: "example.com/m/pkg/a", Dir: "pkg/a"},
		"example.com/m/pkg/skip": {ImportPath: "example.com/m/pkg/skip", Dir: "pkg/skip"},
	}}
	byPkg, order, out := scanGoTestJSON(strings.NewReader(raw), graph)
	timings := finalizeTimings(byPkg, order, []string{"./pkg/a", "./pkg/skip", "./pkg/missing"}, true)
	if !strings.Contains(out, "[build failed]") {
		t.Fatalf("expected non-JSON noise preserved, got %q", out)
	}
	assertPkgTimingState(t, timings, "./pkg/a", true, false)
	assertPkgTimingState(t, timings, "./pkg/skip", false, false)
	assertPkgTimingState(t, timings, "./pkg/missing", false, true)
	assertPassingStampsOnly(t, timings)
}

func assertPkgTimingState(t *testing.T, timings []PackageTiming, pkg string, wantPassed, wantFailed bool) {
	t.Helper()
	for _, tm := range timings {
		if tm.Package == pkg {
			if tm.Passed != wantPassed || tm.Failed != wantFailed {
				t.Fatalf("%s: got Passed=%v Failed=%v, want %v/%v", pkg, tm.Passed, tm.Failed, wantPassed, wantFailed)
			}
			return
		}
	}
	t.Fatalf("missing timing for %s", pkg)
}

func assertPassingStampsOnly(t *testing.T, timings []PackageTiming) {
	t.Helper()
	g := New(t.TempDir(), t.TempDir())
	g.writePassingStamps(timings, map[string]string{"./pkg/a": "ka", "./pkg/skip": "ks", "./pkg/missing": "km"})
	if _, ok := g.readStamp("ka"); !ok {
		t.Fatal("expected passing stamp for ./pkg/a")
	}
	if _, ok := g.readStamp("ks"); ok {
		t.Fatal("must not write passing stamp for skipped package")
	}
	if _, ok := g.readStamp("km"); ok {
		t.Fatal("must not write passing stamp for missing/failed package")
	}
}

func TestStampKeyForwardDepsAndGoSum(t *testing.T) {
	repoDir, baseOID, commitOID := initGoRepoWithTwoPkgs(t)
	ctx := context.Background()
	g := New(repoDir, filepath.Join(repoDir, ".git"))
	treeBase, _ := resolveTreeOID(ctx, gitx.New(repoDir), baseOID)
	treeCommit, _ := resolveTreeOID(ctx, gitx.New(repoDir), commitOID)
	gBase, _, err := g.loadGraph(ctx, repoDir, treeBase)
	if err != nil {
		t.Fatal(err)
	}
	gCommit, _, err := g.loadGraph(ctx, repoDir, treeCommit)
	if err != nil {
		t.Fatal(err)
	}
	bBefore, ok1 := g.packageStampKeys(ctx, repoDir, baseOID, gBase, []string{"./pkg/b"})["./pkg/b"]
	bAfterA, ok2 := g.packageStampKeys(ctx, repoDir, commitOID, gCommit, []string{"./pkg/b"})["./pkg/b"]
	if !ok1 || !ok2 || bBefore == bAfterA {
		t.Fatalf("expected pkg/b stamp key to change when dep pkg/a changes: %q vs %q", bBefore, bAfterA)
	}
	writeRepoFile(t, repoDir, "go.sum", "example.com/x v1.0.0 h1:abc=\n")
	sumCommit := commitAll(t, repoDir, "add go.sum")
	treeSum, _ := resolveTreeOID(ctx, gitx.New(repoDir), sumCommit)
	gSum, _, err := g.loadGraph(ctx, repoDir, treeSum)
	if err != nil {
		t.Fatal(err)
	}
	bAfterSum, ok3 := g.packageStampKeys(ctx, repoDir, sumCommit, gSum, []string{"./pkg/b"})["./pkg/b"]
	if !ok3 || bAfterA == bAfterSum {
		t.Fatalf("expected pkg/b stamp key to change when go.sum changes: %q vs %q", bAfterA, bAfterSum)
	}
}

func TestSlowLimitSkipsUnchangedReverseImporter(t *testing.T) {
	repoDir, _, _ := initGoRepoWithTwoPkgs(t)
	writeRepoFile(t, repoDir, "pkg/b/b_test.go", "package b\nimport (\"testing\"; \"time\")\nconst guide = \"rules/guide.md\"\nfunc TestUse(t *testing.T) { time.Sleep(350 * time.Millisecond); if Use() != 1 { t.Fatal() } }\n")
	baseOID := commitAll(t, repoDir, "make b slower")
	writeRepoFile(t, repoDir, "pkg/a/a.go", "package a\nfunc Val() int { return 1 }\nfunc More() int { return 3 }\n")
	writeRepoFile(t, repoDir, "rules/guide.md", "a file b's test only names\n") // named, not owned: b stays unchanged
	commitOID := commitAll(t, repoDir, "touch only a")

	g := New(repoDir, filepath.Join(repoDir, ".git"))
	slot := &pool.Slot{ID: 0, Dir: repoDir, Budget: 2}
	res := g.Run(context.Background(), slot, RunOptions{
		BaseOID:   baseOID,
		CommitOID: commitOID,
		Scope:     []string{"./pkg/a", "./pkg/b"},
		SlowLimit: 250 * time.Millisecond,
	})
	if !res.Passed {
		t.Fatalf("expected unchanged slow importer ./pkg/b to pass R21, got %+v", res)
	}
	resChanged := g.Run(context.Background(), slot, RunOptions{
		BaseOID:   baseOID,
		CommitOID: commitOID,
		Scope:     []string{"./pkg/a", "./pkg/b"},
		Changed:   []string{"./pkg/b"},
		SlowLimit: 250 * time.Millisecond,
	})
	if resChanged.Passed || len(resChanged.SlowPackages) != 1 || resChanged.SlowPackages[0].Package != "./pkg/b" {
		t.Fatalf("expected explicitly changed slow ./pkg/b to fail R21, got %+v", resChanged)
	}
}

func TestCachedRawPkgUsesCurrentSlotDir(t *testing.T) {
	slot2 := t.TempDir()
	writeRepoFile(t, slot2, "pkg/a/a_test.go", "package a\nconst fixture = \"assets/data.txt\"\n")
	graph := &PkgGraph{Packages: map[string]PkgInfo{
		"example.com/m/pkg/a": {ImportPath: "example.com/m/pkg/a", Dir: "pkg/a"},
	}}
	raw := []rawGoPkg{{
		ImportPath:  "example.com/m/pkg/a",
		Dir:         "pkg/a",
		TestGoFiles: []string{"a_test.go"},
	}}
	changed, full, _ := mapChangedFiles(slot2, graph, raw, []string{"assets/data.txt"})
	if full || !changed["example.com/m/pkg/a"] {
		t.Fatalf("expected slot2 test file reference to own assets/data.txt, got full=%v changed=%v", full, changed)
	}
}

func initGoRepoWithTwoPkgs(t *testing.T) (dir, baseOID, commitOID string) {
	t.Helper()
	dir = t.TempDir()
	runGitTest(t, dir, "init")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Test")

	writeRepoFile(t, dir, "go.mod", "module example.com/m\n\ngo 1.24\n")
	writeRepoFile(t, dir, "pkg/a/a.go", "package a\nfunc Val() int { return 1 }\n")
	writeRepoFile(t, dir, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestVal(t *testing.T) { if Val() != 1 { t.Fatal() } }\n")
	writeRepoFile(t, dir, "pkg/b/b.go", "package b\nimport \"example.com/m/pkg/a\"\nfunc Use() int { return a.Val() }\n")
	writeRepoFile(t, dir, "pkg/b/b_test.go", "package b\nimport \"testing\"\nfunc TestUse(t *testing.T) { if Use() != 1 { t.Fatal() } }\n")
	baseOID = commitAll(t, dir, "initial")

	writeRepoFile(t, dir, "pkg/a/a.go", "package a\nfunc Val() int { return 1 }\nfunc Extra() int { return 2 }\n")
	commitOID = commitAll(t, dir, "update a")
	return dir, baseOID, commitOID
}

func writeRepoFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, dir, msg string) string {
	t.Helper()
	runGitTest(t, dir, "add", "-A")
	runGitTest(t, dir, "commit", "-m", msg)
	return runGitTest(t, dir, "rev-parse", "HEAD")
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestScanGoTestJSONHandlesLargeStream(t *testing.T) {
	var b strings.Builder
	chunk := strings.Repeat("x", 1024)
	for range 2200 { // > 2 MiB, well over proc.MaxCaptureBytes (1 MiB)
		b.WriteString(`{"Action":"output","Package":"example.com/a","Test":"TestBig","Output":"`)
		b.WriteString(chunk)
		b.WriteString(`\n"}` + "\n")
	}
	b.WriteString(`{"Action":"pass","Package":"example.com/a","Elapsed":0.25}` + "\n")
	b.WriteString(`{"Action":"pass","Package":"example.com/b","Elapsed":0.10}` + "\n")

	byPkg, order, diag := scanGoTestJSON(strings.NewReader(b.String()), nil)
	timings := finalizeTimings(byPkg, order, []string{"example.com/a", "example.com/b"}, false)
	if len(timings) != 2 || !timings[0].Passed || !timings[1].Passed || timings[0].Failed || timings[1].Failed {
		t.Fatalf("unexpected timings for >2 MiB stream: %+v", timings)
	}
	if len(diag) > maxGateDiagBytes {
		t.Fatalf("diag length %d exceeds maxGateDiagBytes %d", len(diag), maxGateDiagBytes)
	}
}

func BenchmarkFilterStamps10Pkgs(b *testing.B) {
	dir, head, pkgs := initBenchChainRepo(b, 10)
	g := New(dir, filepath.Join(dir, ".git"))
	ctx := context.Background()
	treeOID, err := resolveTreeOID(ctx, gitx.New(dir), head)
	if err != nil {
		b.Fatal(err)
	}
	graph, _, err := g.loadGraph(ctx, dir, treeOID)
	if err != nil {
		b.Fatal(err)
	}
	rc := goRunCtx{dir: dir, opt: RunOptions{CommitOID: head}, pkgs: pkgs, graph: graph}
	for b.Loop() {
		_, _, keys := g.filterStamps(ctx, rc, DefaultSlowPackageLimit)
		if len(keys) != len(pkgs) {
			b.Fatalf("keys = %d, want %d", len(keys), len(pkgs))
		}
	}
}

func initBenchChainRepo(b *testing.B, n int) (dir, head string, pkgs []string) {
	b.Helper()
	dir = b.TempDir()
	gitB := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeB := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	gitB("init", "-q", "-b", "main")
	writeB("go.mod", "module example.com/b\n\ngo 1.24\n")
	writeB("go.sum", "")
	for i := range n {
		name := string(rune('a' + i))
		rel := "pkg/" + name
		pkgs = append(pkgs, "./"+rel)
		if i == 0 {
			writeB(rel+"/x.go", "package "+name+"\nfunc V() int { return 1 }\n")
		} else {
			prev := string(rune('a' + i - 1))
			writeB(rel+"/x.go", "package "+name+"\nimport \"example.com/b/pkg/"+prev+"\"\nfunc V() int { return "+prev+".V() }\n")
		}
	}
	gitB("add", "-A")
	gitB("commit", "-q", "-m", "init")
	return dir, gitB("rev-parse", "HEAD"), pkgs
}
