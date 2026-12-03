package refs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo returns a repo dir plus n distinct commit OIDs.
func newRepo(t *testing.T, n int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.name", "T")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "commit.gpgsign", "false")
	oids := make([]string, n)
	for i := range oids {
		git(t, dir, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("c%d", i))
		oids[i] = git(t, dir, "rev-parse", "HEAD")
	}
	return dir, oids
}

func submitAll(w *Writer, reqs []Update) []error {
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, u := range reqs {
		wg.Go(func() {
			<-start
			errs[i] = w.Submit(context.Background(), u)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

func TestRefWriterCoalesceAndCAS(t *testing.T) {
	dir, oids := newRepo(t, 2)
	w := NewWriter(dir)
	defer w.Close()

	const n = 4
	creates := make([]Update, n)
	for i := range creates {
		creates[i] = Update{Op: OpCreate, Ref: fmt.Sprintf("%sr%d", LanesPrefix, i), NewOID: oids[0]}
	}
	for i, err := range submitAll(w, creates) {
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	assertCount(t, dir, n)

	// r3 carries a stale OldOID; r0..r2 are innocent and must still land.
	updates := make([]Update, n)
	for i := range updates {
		updates[i] = Update{Op: OpUpdate, Ref: creates[i].Ref, NewOID: oids[1], OldOID: oids[0]}
	}
	updates[n-1].OldOID = oids[1]
	errs := submitAll(w, updates)
	for i, err := range errs[:n-1] {
		if err != nil || git(t, dir, "rev-parse", updates[i].Ref) != oids[1] {
			t.Fatalf("innocent %d: err=%v", i, err)
		}
	}
	assertOnlyBadFailed(t, errs[n-1], updates[n-1].Ref)
	if got := git(t, dir, "rev-parse", updates[n-1].Ref); got != oids[0] {
		t.Fatalf("bad ref moved to %s", got)
	}
}

func assertCount(t *testing.T, dir string, n int) {
	t.Helper()
	entries, err := ListPrefix(context.Background(), dir, LanesPrefix)
	if err != nil || len(entries) != n {
		t.Fatalf("entries: %+v err=%v", entries, err)
	}
}

func assertOnlyBadFailed(t *testing.T, err error, ref string) {
	t.Helper()
	be, ok := errors.AsType[*BatchError](err)
	if !ok || len(be.Failures) != 1 || be.Failures[0].Update.Ref != ref {
		t.Fatalf("bad caller error = %v", err)
	}
}

func TestWriterRejectsInvalidAndClosed(t *testing.T) {
	dir, oids := newRepo(t, 1)
	w := NewWriter(dir)
	ctx := context.Background()
	if err := w.Submit(ctx, Update{Op: OpCreate, Ref: "heads/x", NewOID: oids[0]}); err == nil {
		t.Fatal("expected invalid ref error")
	}
	if err := w.Submit(ctx, Update{Op: OpUpdate, Ref: LanesPrefix + "x"}); err == nil {
		t.Fatal("expected zero NewOID error")
	}
	_ = w.Close()
	err := w.Submit(ctx, Update{Op: OpCreate, Ref: LanesPrefix + "x", NewOID: oids[0]})
	if !errors.Is(err, ErrWriterClosed) {
		t.Fatalf("closed writer err = %v", err)
	}
}

func TestListPrefixAndQueueRefOrdering(t *testing.T) {
	dir, oids := newRepo(t, 1)
	stamps := []int64{900, 5, 20_000_000_000_000_000, 100}
	var updates []Update
	for i, ts := range stamps {
		updates = append(updates, Update{Op: OpCreate, Ref: QueueRef("refs/heads/feat/x", fmt.Sprintf("l%d", i), ts), NewOID: oids[0]})
	}
	other := Update{Op: OpCreate, Ref: QueueRef("main", "z", 1), NewOID: oids[0]}
	if err := UpdateDirect(context.Background(), dir, append(updates, other)...); err != nil {
		t.Fatal(err)
	}
	got, err := ListPrefix(context.Background(), dir, QueuePrefixFor("feat/x"))
	if err != nil {
		t.Fatal(err)
	}
	var lanes []string
	for _, e := range got {
		lanes = append(lanes, e.Ref[strings.LastIndex(e.Ref, "-")+1:])
		if e.OID != oids[0] {
			t.Fatalf("entry OID = %s", e.OID)
		}
	}
	if want := []string{"l1", "l3", "l0", "l2"}; !slices.Equal(lanes, want) {
		t.Fatalf("queue order = %v, want %v", lanes, want)
	}
	if _, err := ListPrefix(context.Background(), dir, " "); err == nil {
		t.Fatal("expected empty prefix error")
	}
	if want := "refs/land-queue/feat--x/00000000000000000005-l1"; got[0].Ref != want {
		t.Fatalf("first ref = %q, want %q", got[0].Ref, want)
	}
}

func TestTargetSlugAndFormats(t *testing.T) {
	cases := map[string]string{
		"refs/heads/feat/x": "feat--x",
		"":                  "HEAD",
		"..":                "HEAD",
		"a..b":              "HEAD",
		"../x":              "HEAD",
		"a b:c":             "a-b-c",
		"a@{b":              "a--b",
		"x.lock":            "x",
		".hidden.":          "hidden",
		"  main  ":          "main",
	}
	for in, want := range cases {
		if got := TargetSlug(in); got != want {
			t.Errorf("TargetSlug(%q) = %q, want %q", in, got, want)
		}
	}
	if got := QueueRef("main", "l", -7); got != "refs/land-queue/main/00000000000000000000-l" {
		t.Errorf("negative ts QueueRef = %q", got)
	}
	if got := LandedRef("a/b"); got != "refs/lanes/a--b/landed" {
		t.Errorf("LandedRef = %q", got)
	}
}

func assertFastMatchesGit(t *testing.T, probe, prefix string) {
	t.Helper()
	fast, ok := listPrefixFast(probe, prefix)
	if !ok {
		t.Fatalf("listPrefixFast(%s) fell back", probe)
	}
	out, err := execGit(context.Background(), probe, nil, true, "for-each-ref", "--format=%(refname)%00%(objectname)", prefix)
	if err != nil {
		t.Fatal(err)
	}
	want := parseEntries(out)
	if !slices.Equal(fast, want) {
		t.Fatalf("listPrefixFast(%s) = %+v, want %+v", probe, fast, want)
	}
}

func TestListPrefixFastMatchesGitPackedLooseAndWorktree(t *testing.T) {
	dir, oids := newRepo(t, 2)
	r1 := QueueRef("main", "alpha", 10)
	r2 := QueueRef("main", "beta", 20)
	r3 := QueueRef("main", "gamma", 30)
	if err := UpdateDirect(context.Background(), dir,
		Update{Op: OpCreate, Ref: r1, NewOID: oids[0]},
		Update{Op: OpCreate, Ref: r2, NewOID: oids[0]},
	); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "pack-refs", "--all")
	// Loose update overrides packed r2; r3 is purely loose.
	if err := UpdateDirect(context.Background(), dir,
		Update{Op: OpUpdate, Ref: r2, NewOID: oids[1], OldOID: oids[0]},
		Update{Op: OpCreate, Ref: r3, NewOID: oids[1]},
	); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", "-b", "wt-branch", wt)
	for _, probe := range []string{dir, wt} {
		assertFastMatchesGit(t, probe, QueuePrefixFor("main"))
	}
	// Symbolic ref under prefix must fall back to git and still resolve cleanly.
	git(t, dir, "symbolic-ref", LanesPrefix+"sym", "refs/heads/main")
	if _, ok := listPrefixFast(dir, LanesPrefix); ok {
		t.Fatal("expected symbolic ref under prefix to fall back to git")
	}
	got, err := ListPrefix(context.Background(), dir, LanesPrefix)
	if err != nil || len(got) != 1 || got[0].OID != oids[1] {
		t.Fatalf("ListPrefix with symref = %+v, %v", got, err)
	}
}
