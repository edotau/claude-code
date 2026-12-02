package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fixture is a temp repo: main and feat diverge from base; clash conflicts with main on b.txt.
type fixture struct {
	dir  string
	base string
}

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

// need fails the test fatally with msg when ok is false.
func need(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "edit "+name+" "+content)
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.name", "T")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "commit.gpgsign", "false")
	commitFile(t, dir, "a.txt", "a0\n")
	commitFile(t, dir, "b.txt", "b0\n")
	base := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "-q", "-b", "feat")
	commitFile(t, dir, "a.txt", "feat\n")
	commitFile(t, dir, "c.txt", "c\n")
	git(t, dir, "checkout", "-q", "-b", "clash", base)
	commitFile(t, dir, "b.txt", "clash\n")
	git(t, dir, "checkout", "-q", "main")
	commitFile(t, dir, "b.txt", "main\n")
	return fixture{dir: dir, base: base}
}

func TestMergeTreeCleanAndConflict(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := New(f.dir)

	clean, err := r.MergeTree(ctx, f.base, "main", "feat")
	need(t, err == nil && clean.Clean && clean.TreeOID != "" && len(clean.Conflicts) == 0,
		"clean merge: %+v err=%v", clean, err)
	need(t, git(t, f.dir, "show", clean.TreeOID+":a.txt") == "feat", "merged a.txt wrong")
	need(t, git(t, f.dir, "show", clean.TreeOID+":b.txt") == "main", "merged b.txt wrong")

	bad, err := r.MergeTree(ctx, f.base, "main", "clash")
	need(t, err == nil && !bad.Clean && bad.TreeOID != "" && slices.Equal(bad.Conflicts, []string{"b.txt"}),
		"conflicting merge: %+v err=%v", bad, err)

	b, err := NewMergeTreeBatch(ctx, f.dir)
	need(t, err == nil, "NewMergeTreeBatch: %v", err)
	defer b.Close()
	for range 2 { // worker must stay usable across requests
		assertBatchMatches(t, b, f.base, "main", "feat", clean)
		assertBatchMatches(t, b, f.base, "main", "clash", bad)
	}
	noBase, err := b.Check(ctx, "", "main", "feat")
	need(t, err == nil && noBase.Clean && noBase.TreeOID == clean.TreeOID, "no base: %+v err=%v", noBase, err)
	_, err = b.Check(ctx, "", "main\nfeat", "feat")
	need(t, err != nil, "expected newline injection to be rejected")
}

func assertBatchMatches(t *testing.T, b *MergeTreeBatch, base, ours, theirs string, want MergeTreeResult) {
	t.Helper()
	got, err := b.Check(context.Background(), base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if got.Clean != want.Clean || got.TreeOID != want.TreeOID || !slices.Equal(got.Conflicts, want.Conflicts) {
		t.Fatalf("batch %s/%s = %+v, want %+v", ours, theirs, got, want)
	}
}

func TestReplayAndFallback(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := New(f.dir)
	featTip := git(t, f.dir, "rev-parse", "feat")

	a, conflictA, err := r.Replay(ctx, "main", f.base, "feat")
	need(t, err == nil && !conflictA && a != "", "Replay: %q conflict=%v err=%v", a, conflictA, err)
	b, conflictB, err := r.ReplayFallback(ctx, "main", f.base, "feat")
	need(t, err == nil && !conflictB && b != "", "Fallback: %q conflict=%v err=%v", b, conflictB, err)
	treeA := git(t, f.dir, "rev-parse", a+"^{tree}")
	treeB := git(t, f.dir, "rev-parse", b+"^{tree}")
	need(t, treeA == treeB, "tree mismatch: replay=%s fallback=%s", treeA, treeB)
	need(t, git(t, f.dir, "show", treeA+":b.txt") == "main", "replayed b.txt wrong")

	fns := map[string]func(context.Context, string, string, string) (string, bool, error){
		"Replay": r.Replay, "ReplayFallback": r.ReplayFallback,
	}
	for name, fn := range fns {
		clashTip := git(t, f.dir, "rev-parse", "clash")
		tip, conflict, err := fn(ctx, "main", f.base, "clash")
		need(t, err == nil && conflict && tip == "", "%s: tip=%q conflict=%v err=%v", name, tip, conflict, err)
		assertUntouched(t, f.dir, clashTip)
	}
	need(t, git(t, f.dir, "rev-parse", "feat") == featTip, "feat moved")
}

func assertUntouched(t *testing.T, dir, clashTip string) {
	t.Helper()
	need(t, git(t, dir, "rev-parse", "clash") == clashTip, "source branch moved")
	need(t, git(t, dir, "status", "--porcelain") == "", "worktree dirty")
	need(t, git(t, dir, "for-each-ref", "refs/heads/_lanes_replay") == "", "replay ref leaked")
}

func TestCatFileBatchAndWorktreeList(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := New(f.dir)
	checkCatFile(t, f)

	wt := filepath.Join(t.TempDir(), "wt")
	git(t, f.dir, "worktree", "add", "-q", "-b", "side", wt, f.base)
	entries, err := r.WorktreeList(ctx)
	need(t, err == nil && len(entries) == 2, "WorktreeList: %+v err=%v", entries, err)
	need(t, entries[0].Branch == "main" && entries[1].Branch == "side" && entries[1].Head == f.base,
		"unexpected entries: %+v", entries)
	need(t, samePath(t, entries[1].Path, wt), "worktree path %q != %q", entries[1].Path, wt)

	for name, content := range map[string]string{"a.txt": "dirty\n", "u.txt": "u\n"} {
		need(t, os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644) == nil, "write %s", name)
	}
	st, err := r.StatusV2(ctx)
	want := []StatusEntry{{XY: ".M", Path: "a.txt"}, {XY: "??", Path: "u.txt"}}
	need(t, err == nil && slices.Equal(st, want), "StatusV2 = %+v err=%v, want %+v", st, err, want)
	checkPatchIDAndCherry(t, f)
}

func checkCatFile(t *testing.T, f fixture) {
	t.Helper()
	ctx := context.Background()
	b, err := NewCatFileBatch(ctx, f.dir)
	need(t, err == nil, "NewCatFileBatch: %v", err)
	defer b.Close()
	oid, typ, size, ok, err := b.Check(ctx, f.base)
	need(t, err == nil && ok && oid == f.base && typ == "commit" && size > 0,
		"existing: %q %q %d %v %v", oid, typ, size, ok, err)
	oid, _, _, ok, err = b.Check(ctx, strings.Repeat("ab", 20))
	need(t, err == nil && !ok && oid == "", "missing: %q %v %v", oid, ok, err)
	_, typ, _, ok, err = b.Check(ctx, "main^{tree}")
	need(t, err == nil && ok && typ == "tree", "tree after miss: %q %v %v", typ, ok, err)
}

func samePath(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	return ra == rb
}

func checkPatchIDAndCherry(t *testing.T, f fixture) {
	t.Helper()
	ctx := context.Background()
	r := New(f.dir)
	id, err := r.PatchID(ctx, f.base, "feat")
	if err != nil || len(id) < 40 {
		t.Fatalf("PatchID = %q err=%v", id, err)
	}
	if empty, err := r.PatchID(ctx, f.base, f.base); err != nil || empty != "" {
		t.Fatalf("empty PatchID = %q err=%v", empty, err)
	}
	f1 := git(t, f.dir, "rev-parse", "feat~1")
	f2 := git(t, f.dir, "rev-parse", "feat")
	got, err := r.Cherry(ctx, "main", "feat")
	if err != nil || !slices.Equal(got, []string{f1, f2}) {
		t.Fatalf("Cherry = %v err=%v, want [%s %s]", got, err, f1, f2)
	}
	git(t, f.dir, "stash", "-u", "-q")
	git(t, f.dir, "branch", "pick", "main")
	git(t, f.dir, "switch", "-q", "pick")
	git(t, f.dir, "cherry-pick", f1)
	git(t, f.dir, "switch", "-q", "main")
	got, err = r.Cherry(ctx, "pick", "feat")
	if err != nil || !slices.Equal(got, []string{f2}) {
		t.Fatalf("Cherry after pick = %v err=%v, want [%s]", got, err, f2)
	}
}
