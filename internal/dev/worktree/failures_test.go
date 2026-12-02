package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestFailures(t *testing.T) {
	root := t.TempDir()
	f := Failure{Kind: FailBench, Subject: "x", Summary: "boom\nline two", Time: time.Now().Unix()}
	if ok, err := ReportFailure(root, f); !ok || err != nil {
		t.Fatalf("first report = %v, %v", ok, err)
	}
	for _, s := range []string{"a", "b"} {
		got, more, err := FailuresSinceWithin(root, s, 3, time.Minute)
		if err != nil || len(got) != 1 || more != 0 || strings.Contains(got[0].Summary, "\n") {
			t.Fatalf("session %s first drain = %+v, %d, %v", s, got, more, err)
		}
		if got, _, _ := FailuresSinceWithin(root, s, 3, time.Minute); len(got) != 0 {
			t.Fatalf("session %s saw %+v twice", s, got)
		}
	}
	if ok, _ := ReportFailure(root, f); ok {
		t.Fatal("repeat inside the window was appended")
	}
	if ok, _ := ReportFailure(root, Failure{Kind: FailBench, Subject: "y"}); !ok {
		t.Fatal("distinct subject dropped")
	}
	if got, _, _ := FailuresSinceWithin(root, "a", 3, time.Minute); len(got) != 1 || got[0].Subject != "y" {
		t.Fatalf("known cursor drain = %+v, want only y", got)
	}
	if _, err := ReportFailure(root, Failure{Kind: "nope", Subject: "x"}); err == nil {
		t.Fatal("unknown kind accepted")
	}
	id := FailureID(FailBench, "x")
	if h, err := ClaimFailure(root, id, "a"); h != "a" || err != nil {
		t.Fatalf("first claim = %q, %v", h, err)
	}
	if h, _ := ClaimFailure(root, id, "b"); h != "a" {
		t.Fatalf("second claim holder = %q, want a", h)
	}
	if err := DoneFailure(root, id); err != nil {
		t.Fatal(err)
	}
	if h, done := FailureHolder(root, id); h != "a" || !done {
		t.Fatalf("holder = %q done = %v", h, done)
	}
	if _, err := ClaimFailure(root, "../../etc", "a"); err == nil {
		t.Fatal("path-like id accepted")
	}
}

func TestAutofixHeld(t *testing.T) {
	repo, root := gitRepo(t), t.TempDir()
	hosttest.WriteRel(t, repo, ".git/refs/heads/worktree-autofix-abcdef0", readRef(t, repo, "refs/heads/main")+"\n")
	held, free := "lane@abcdef0", "lane@1234567"
	for _, subj := range []string{held, free} {
		if _, err := ReportFailure(root, Failure{Kind: FailAudit, Subject: subj, Repo: repo}); err != nil {
			t.Fatal(err)
		}
	}
	if h, _ := ClaimFailure(root, FailureID(FailAudit, held), "a"); h != "autofix" {
		t.Fatalf("held holder = %q, want autofix", h)
	}
	if h, _ := ClaimFailure(root, FailureID(FailAudit, free), "a"); h != "a" {
		t.Fatalf("free holder = %q, want a", h)
	}
}

func TestFailuresSinceWithinTimeoutKeepsCursor(t *testing.T) {
	root := t.TempDir()
	if _, err := ReportFailure(root, Failure{Kind: FailAudit, Subject: "a", Summary: "s"}); err != nil {
		t.Fatal(err)
	}
	err := paths.WithFileLock(failuresLog(root), func() error {
		_, _, err := FailuresSinceWithin(root, "sess", 5, 50*time.Millisecond)
		return err
	})
	if !errors.Is(err, paths.ErrLockTimeout) {
		t.Fatalf("err = %v, want ErrLockTimeout", err)
	}
	lines, _, err := FailuresSinceWithin(root, "sess", 5, time.Second)
	if err != nil || len(lines) != 1 {
		t.Fatalf("after timeout: lines=%d err=%v, want the failure still unseen", len(lines), err)
	}
}

// TestNextOffer: one session per lease, DirectiveMax deliveries, then the fallback once.
func TestNextOffer(t *testing.T) {
	lease := int64(offerLease / time.Second)
	o, res := nextOffer(failureOffer{}, "s1", 100, true)
	steps := []struct {
		slug     string
		at       int64
		fallback bool
		want     OfferResult
	}{
		{"s2", 100 + lease - 1, true, OfferNone},  // s1's lease
		{"s1", 100 + lease, true, OfferDirective}, // a delivery the hook may have lost comes back after the lease
		{"s2", 100 + lease, true, OfferNone},      // s1's second lease
		{"s3", 100 + 3*lease, false, OfferNone},   // Stop has no plain notice
		{"s3", 100 + 3*lease, true, OfferNotice},
		{"s4", 100 + 5*lease, true, OfferNone},
	}
	if res != OfferDirective {
		t.Fatalf("first offer = %v", res)
	}
	for i, s := range steps {
		if o, res = nextOffer(o, s.slug, s.at, s.fallback); res != s.want {
			t.Fatalf("step %d (%s) = %v, want %v (%+v)", i, s.slug, res, s.want, o)
		}
	}
	root := t.TempDir()
	id := FailureID(FailAudit, "c")
	if _, err := ClaimFailure(root, id, "peer"); err != nil {
		t.Fatal(err)
	}
	if res, err := OfferFailure(t.Context(), root, Failure{ID: id, Kind: FailAudit, Subject: "c"}, "s1", true); res != OfferOwned || err != nil {
		t.Fatalf("claimed offer = %v, %v", res, err)
	}
}

func TestFailureRefInGitDir(t *testing.T) {
	g := t.TempDir()
	ref := "refs/heads/worktree-autofix-abc1234"
	if found, ok := refInGitDir(g, ref); found || !ok {
		t.Fatalf("empty = %v,%v", found, ok)
	}
	if err := os.WriteFile(filepath.Join(g, "packed-refs"), []byte("# pack\n1234 "+ref+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if found, ok := refInGitDir(g, ref); !found || !ok {
		t.Fatalf("packed = %v,%v", found, ok)
	}
	if found, _ := refInGitDir(g, ref+"x"); found {
		t.Fatal("prefix matched")
	}
	_ = os.Remove(filepath.Join(g, "packed-refs"))
	_ = os.MkdirAll(filepath.Join(g, "refs", "heads"), 0o700)
	_ = os.WriteFile(filepath.Join(g, "refs", "heads", "worktree-autofix-abc1234"), []byte("1\n"), 0o600)
	if found, ok := refInGitDir(g, ref); !found || !ok {
		t.Fatalf("loose = %v,%v", found, ok)
	}
	if _, ok := refInGitDir(filepath.Join(g, "nope"), ref); ok {
		t.Fatal("missing dir must defer to git")
	}
}
