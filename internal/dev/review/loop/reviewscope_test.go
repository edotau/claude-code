package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// scopeRepo is one repo every scopedApply call shares, with its base tree cached per before text.
var scopeRepo struct {
	once  sync.Once
	dir   string
	trees map[string]string
}

// scopeRepoAt is the shared repo with a.txt holding before, and its base tree.
func scopeRepoAt(t *testing.T, before string) (dir, tree string) {
	t.Helper()
	scopeRepo.once.Do(func() {
		tmp, err := os.MkdirTemp("", "scope-repo")
		if err != nil {
			t.Fatal(err)
		}
		scopeRepo.dir, scopeRepo.trees = hosttest.RepoAt(t, filepath.Join(tmp, "repo")), map[string]string{}
	})
	dir = scopeRepo.dir
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, ok := scopeRepo.trees[before]
	if !ok {
		var err error
		if tree, err = treeOf(context.Background(), dir, ""); err != nil {
			t.Fatal(err)
		}
		scopeRepo.trees[before] = tree
	}
	return dir, tree
}

// scopedApply is scopedPatch's patch and dropped files for a leaf rewriting a.txt, and a.txt with the patch applied.
func scopedApply(t *testing.T, before, after string, scope []hunk) (patch string, dropped []string, applied string) {
	t.Helper()
	ctx := context.Background()
	dir, tree := scopeRepoAt(t, before)
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte(after), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, dropped, err := scopedPatch(ctx, dir, tree, map[string][]hunk{"a.txt": scope})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	if patch != "" {
		if _, err := gitIn(ctx, dir, "", patch, "apply", "--unidiff-zero"); err != nil {
			t.Fatalf("patch does not apply: %v\n%s", err, patch)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return patch, dropped, string(b)
}

func TestScopedPatchMixedHunksRenumber(t *testing.T) {
	before := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n"
	// insert two lines after l2 (in scope), rewrite l5 (out of scope), rewrite l8 (in scope)
	after := "l1\nl2\nx\ny\nl3\nl4\nL5\nl6\nl7\nL8\nl9\n"
	scope := []hunk{{start: 3, added: 2}, {start: 8, added: 1}}
	patch, dropped, got := scopedApply(t, before, after, scope)
	if want := "l1\nl2\nx\ny\nl3\nl4\nl5\nl6\nl7\nL8\nl9\n"; got != want {
		t.Errorf("applied = %q, want only the in-scope hunks: %q", got, want)
	}
	for _, h := range []string{"@@ -2,0 +3,2 @@", "@@ -8,1 +10,1 @@"} { // the second hunk's new side shifts by the first's +2
		if !strings.Contains(patch, h) {
			t.Errorf("patch lacks header %q:\n%s", h, patch)
		}
	}
	if strings.Contains(patch, "L5") || len(dropped) != 1 || dropped[0] != "a.txt" {
		t.Errorf("out-of-scope hunk kept (dropped=%v):\n%s", dropped, patch)
	}
}

func TestScopedPatchOutOfScopeLengthChangeRenumbers(t *testing.T) {
	before := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n"
	cases := []struct{ name, after, want string }{
		{"insertion", "l1\nl2\nx\ny\nl3\nl4\nl5\nl6\nl7\nL8\nl9\n", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nL8\nl9\n"},
		{"deletion", "l1\nl3\nl4\nl5\nl6\nl7\nL8\nl9\n", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nL8\nl9\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// only the l8 rewrite is in scope; the earlier length-changing hunk is dropped, so no shift applies
			patch, dropped, got := scopedApply(t, before, c.after, []hunk{{start: 8, added: 1}})
			if got != c.want {
				t.Errorf("applied = %q, want %q\n%s", got, c.want, patch)
			}
			if !strings.Contains(patch, "@@ -8,1 +8,1 @@") {
				t.Errorf("patch lacks renumbered header:\n%s", patch)
			}
			if len(dropped) != 1 || dropped[0] != "a.txt" {
				t.Errorf("dropped = %v, want [a.txt]", dropped)
			}
		})
	}
}

func TestScopedPatchDeletionAndNoFinalNewline(t *testing.T) {
	// a pure deletion in scope: l2 goes, the rewrite of l4 is out of scope
	patch, _, got := scopedApply(t, "l1\nl2\nl3\nl4\n", "l1\nl3\nL4\n", []hunk{{start: 2, added: 1}})
	if want := "l1\nl3\nl4\n"; got != want {
		t.Errorf("deletion: applied = %q, want %q\n%s", got, want, patch)
	}
	// no newline at the end of file on either side survives the round trip
	patch, dropped, got := scopedApply(t, "a\nb\nc", "a\nb\nC", []hunk{{start: 3, added: 1}})
	if got != "a\nb\nC" || len(dropped) != 0 {
		t.Errorf("no final newline: applied = %q dropped=%v\n%s", got, dropped, patch)
	}
	// negative control: the same edit outside its scope is dropped whole
	patch, dropped, got = scopedApply(t, "a\nb\nc", "a\nb\nC", []hunk{{start: 1, added: 1}})
	if patch != "" || got != "a\nb\nc" || len(dropped) != 1 {
		t.Errorf("out of scope: patch=%q applied=%q dropped=%v", patch, got, dropped)
	}
}

// TestFileInScopeDeletion: git writes a file deletion as one hunk; in scope it is kept with its header, else dropped.
func TestFileInScopeDeletion(t *testing.T) {
	patch := "diff --git a/a.txt b/a.txt\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/a.txt\n+++ /dev/null" +
		"\n@@ -1,3 +0,0 @@\n-a\n-b\n-c\n"
	if kept, whole := fileInScope(patch, []hunk{{start: 1, added: 3}}); !whole || !strings.Contains(kept, "deleted file mode") ||
		!strings.Contains(kept, "@@ -1,3 +0,0 @@") {
		t.Errorf("in scope: kept=%q whole=%v, want the deletion intact", kept, whole)
	}
	if kept, _ := fileInScope(patch, []hunk{{start: 10, added: 2}}); kept != "" { // negative control
		t.Errorf("out of scope: kept=%q, want dropped", kept)
	}
}

// laneFixture is a repo with a.txt, b.txt and d.txt committed, plus a linked lane checkout of it.
func laneFixture(t *testing.T) (repo, lane string) {
	repo = hosttest.Repo(t)
	for _, f := range []string{"a.txt", "b.txt", "d.txt"} {
		hosttest.WriteRel(t, repo, f, f+"\n")
	}
	hosttest.In(t, repo, "add", "a.txt", "b.txt", "d.txt")
	hosttest.In(t, repo, "commit", "-qm", "base")
	lane = filepath.Join(t.TempDir(), "lane")
	hosttest.In(t, repo, "worktree", "add", "-q", "-b", "lane", lane)
	return repo, lane
}

// commitFixes commits only the fix pass's own edits in a linked lane; earlier dirt stays, the primary commits nothing.
func TestCommitFixesCommitsOnlyTheFixPassEdits(t *testing.T) {
	ctx := context.Background()
	repo, lane := laneFixture(t)
	for _, dir := range []string{lane, repo} {
		hosttest.WriteRel(t, dir, "b.txt", "owner edit\n") // dirty before the fix pass
		before, berr := dirtyPaths(ctx, dir)
		if berr != nil {
			t.Fatal(berr)
		}
		hosttest.WriteRel(t, dir, "a.txt", "fixed\n")
		hosttest.WriteRel(t, dir, "b.txt", "owner edit\nfixer edit\n") // an already-dirty file the pass edits again
		hosttest.WriteRel(t, dir, "c.txt", "new\n")
		if err := os.Remove(filepath.Join(dir, "d.txt")); err != nil { // a deletion by the pass
			t.Fatal(err)
		}
		head := hosttest.In(t, dir, "rev-parse", "HEAD")
		d := &reviewLoop{root: dir, st: reviewFile{ID: "r1", Rounds: []reviewRound{{N: 1}}}}
		if err := d.commitFixes(ctx, before, nil); err != nil {
			t.Fatal(err)
		}
		status := hosttest.In(t, dir, "status", "--porcelain")
		if dir == repo { // negative control: the primary checkout is never committed
			if hosttest.In(t, dir, "rev-parse", "HEAD") != head {
				t.Errorf("primary checkout got a commit")
			}
			continue
		}
		files := strings.Fields(hosttest.In(t, dir, "show", "--name-only", "--format=", "HEAD"))
		if got := strings.Join(files, " "); got != "a.txt c.txt d.txt" {
			t.Errorf("fix commit paths = %q, want a.txt c.txt d.txt", got)
		}
		if subj := hosttest.In(t, dir, "log", "-1", "--format=%s"); !strings.Contains(subj, "fix(review): round 1 fixes (r1)") {
			t.Errorf("fix commit subject = %q", subj)
		}
		if lines := strings.Fields(status); len(lines) != 2 || lines[1] != "b.txt" {
			t.Errorf("status after = %q, want only b.txt dirty", status)
		}
		// a baseline error leaves HEAD unchanged and the new edit uncommitted
		hosttest.WriteRel(t, dir, "a.txt", "again\n")
		head = hosttest.In(t, dir, "rev-parse", "HEAD")
		if err := d.commitFixes(ctx, nil, errors.New("no baseline")); err == nil {
			t.Errorf("baseline error: commitFixes returned nil")
		}
		if hosttest.In(t, dir, "rev-parse", "HEAD") != head || !strings.Contains(hosttest.In(t, dir, "status", "--porcelain"), "a.txt") {
			t.Errorf("baseline error moved HEAD or committed a.txt")
		}
	}
}

func TestLaneScopeUsed(t *testing.T) {
	ctx := context.Background()
	_, store := initLaneReviewRepo(t)
	laneDir := makeReviewLane(t, store, "lane-scope", "lane.txt", "v1\n")
	laneBase := runLaneGit(t, laneDir, "rev-parse", refs.WorktreeBaseRef)
	laneHead := runLaneGit(t, laneDir, "rev-parse", "HEAD")

	// Clean linked lane uses WorktreeBaseRef implicitly and for --base main while keeping explicit scopes.
	if s, ok := laneScopeUsed(ctx, laneDir, diffScope{Kind: "uncommitted"}, false); !ok || s.Kind != "base" || s.Ref != laneBase {
		t.Fatalf("implicit clean lane = (%+v, %v); want base=%s", s, ok, laneBase)
	}
	if s, ok := laneScopeUsed(ctx, laneDir, diffScope{Kind: "uncommitted"}, true); ok || s.Kind != "uncommitted" {
		t.Fatalf("explicit --uncommitted = (%+v, %v); want uncommitted", s, ok)
	}
	if s, ok := laneScopeUsed(ctx, laneDir, diffScope{Kind: "base", Ref: "main"}, false); !ok || s.Ref != laneBase {
		t.Fatalf("--base main = (%+v, %v); want base=%s", s, ok, laneBase)
	}
	if s, ok := laneScopeUsed(ctx, laneDir, diffScope{Kind: "base", Ref: laneHead}, false); ok || s.Ref != laneHead {
		t.Fatalf("narrower --base = (%+v, %v); want preserved %s", s, ok, laneHead)
	}
}

func rebaseLaneOntoMainFile(t *testing.T, mainDir, laneDir, file, body string) string {
	t.Helper()
	hosttest.WriteRel(t, mainDir, file, body)
	runLaneGit(t, mainDir, "add", file)
	runLaneGit(t, mainDir, "commit", "-m", file)
	newMain := runLaneGit(t, mainDir, "rev-parse", "HEAD")
	runLaneGit(t, laneDir, "rebase", newMain)
	runLaneGit(t, laneDir, "update-ref", refs.WorktreeBaseRef, newMain)
	return newMain
}

func setupRebaseReview(t *testing.T) (mainDir, laneDir, laneBase string, st reviewFile) {
	t.Helper()
	ctx := context.Background()
	mainDir, store := initLaneReviewRepo(t)
	laneDir = makeReviewLane(t, store, "lane-scope", "lane.txt", "v1\n")
	laneBase = runLaneGit(t, laneDir, "rev-parse", refs.WorktreeBaseRef)
	laneHead := runLaneGit(t, laneDir, "rev-parse", "HEAD")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	var err error
	st, err = startReview(ctx, laneDir, laneHead, laneBase)
	if err != nil {
		t.Fatal(err)
	}
	st.LaneBase = true
	st.Rounds = []reviewRound{{N: 1, ReviewedSHA: laneHead, ReviewedPatchID: patchOf(laneDir, laneBase)}}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	return mainDir, laneDir, laneBase, st
}

func TestStaleRoundOnRebase(t *testing.T) {
	ctx := context.Background()
	mainDir, laneDir, laneBase, st := setupRebaseReview(t)

	// Same-patch rebase moves WorktreeBaseRef forward; staleRound adopts it while diverged patches mark stale.
	newMain := rebaseLaneOntoMainFile(t, mainDir, laneDir, "upstream.txt", "up\n")
	d := &reviewLoop{root: laneDir, base: laneBase, st: st}
	if stale, err := d.staleRound(ctx); err != nil || stale || d.base != newMain {
		t.Fatalf("same-patch rebase: stale=%v err=%v base=%s; want false, nil, %s", stale, err, d.base, newMain)
	}
	hosttest.WriteRel(t, laneDir, "lane.txt", "v2\n")
	runLaneGit(t, laneDir, "add", "lane.txt")
	runLaneGit(t, laneDir, "commit", "-m", "diverge")
	if stale, err := d.staleRound(ctx); err != nil || !stale {
		t.Fatalf("diverged patch: stale=%v err=%v; want true, nil", stale, err)
	}
}

func TestResumeReviewDropsReviewedTreeOnRebase(t *testing.T) {
	ctx := context.Background()
	mainDir, laneDir, _, st := setupRebaseReview(t)
	preRebaseTree, err := treeOf(ctx, laneDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := updateReview(st.ID, func(s *reviewFile) error { s.ReviewedTree = preRebaseTree; return nil }); err != nil {
		t.Fatal(err)
	}
	newMain2 := rebaseLaneOntoMainFile(t, mainDir, laneDir, "upstream2.txt", "up2\n")
	resumed, patch, _, err := resumeReview(ctx, laneDir, laneDir, st.ID)
	if err != nil || resumed.Base != newMain2 || resumed.ReviewedTree != "" ||
		strings.Contains(string(patch), "upstream2.txt") || !strings.Contains(string(patch), "lane.txt") {
		t.Fatalf("resumeReview after rebase: base=%s want=%s tree=%q err=%v patch=%q", resumed.Base, newMain2, resumed.ReviewedTree, err, string(patch))
	}
}
