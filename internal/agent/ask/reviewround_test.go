package ask

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/hooks/quality"
)

// report is one completed reviewer's findings, the input addRound takes.
func report(agent string, fs ...quality.Finding) reviewReport {
	return reviewReport{Run: reviewerRun{Agent: agent, Status: "completed"}, Findings: fs}
}

func finding(sev, file string, line int, claim string) quality.Finding {
	return quality.Finding{Severity: sev, File: file, Line: line, Text: claim}
}

func TestRoundIDsAndStop(t *testing.T) {
	st := newReviewFile("head", "head", nil)
	r := st.addRound([]reviewReport{report("codex",
		finding("HIGH", "a.go", 10, "nil deref when the list is empty"),
		finding("LOW", "b.go", 3, "typo in a comment"))})
	if got := []string{r.Findings[0].ID, r.Findings[1].ID}; got[0] != "codex-1-1" || got[1] != "codex-1-2" {
		t.Fatalf("ids = %v, want codex-1-1 codex-1-2", got)
	}
	if reason, done := st.stop(); done {
		t.Errorf("an open HIGH stopped the review as %q", reason)
	}
	st.Rounds[0].Findings[0].Resolution = "escalate"
	if reason, done := st.stop(); !done || reason != "clean" {
		t.Errorf("only a LOW left open: stop = %q %v, want clean", reason, done)
	}
}

func TestContestNeedsReadableCite(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(strings.Repeat("line\n", 12)), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 10, "nil deref when the list is empty"))})
	for _, cite := range []string{"", "intentional", "a.go:99", "missing.go:1", "../a.go:1"} {
		if err := st.resolve(root, "codex-1-1", "contest", cite); err == nil {
			t.Errorf("contest with cite %q was accepted", cite)
		}
	}
	if err := st.resolve(root, "codex-1-1", "contest", "a.go:5"); err != nil {
		t.Fatalf("contest with a readable cite: %v", err)
	}
	if len(st.Settled) != 1 || st.Settled[0].Cite != "a.go:5" {
		t.Errorf("settled = %+v, want the contested finding with its cite", st.Settled)
	}
}

func TestSettledSuppressesOnlyTheSameIssue(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(strings.Repeat("line\n", 20)), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 10, "nil deref when the list is empty"))})
	if err := st.resolve(root, "codex-1-1", "contest", "a.go:10"); err != nil {
		t.Fatal(err)
	}
	r := st.addRound([]reviewReport{report("codex",
		finding("HIGH", "a.go", 12, "nil deref when the list is empty here"),
		finding("HIGH", "a.go", 11, "wrong exit code returned after a timeout"))})
	if len(r.Suppressed) != 1 || r.Suppressed[0].SettledID != "codex-1-1" {
		t.Errorf("suppressed = %+v, want the repeated nil-deref claim", r.Suppressed)
	}
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Claim, "exit code") {
		t.Errorf("findings = %+v, want the different nearby claim kept open", r.Findings)
	}
}

func TestFixedThenRaisedAgainIsChurn(t *testing.T) {
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 10, "nil deref when the list is empty"))})
	if err := st.resolve(t.TempDir(), "codex-1-1", "fix", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.recordFix("codex-1-1", fixSpan{File: "a.go", Start: 8, End: 12}); err != nil {
		t.Fatal(err)
	}
	r := st.addRound([]reviewReport{report("codex",
		finding("HIGH", "a.go", 11, "the new guard returns before the lock is released"),
		finding("HIGH", "a.go", 90, "unrelated: the retry count is off by one"))})
	if !r.Findings[0].Reopened || r.Findings[1].Reopened {
		t.Errorf("reopened = %v %v, want only the finding inside the fix span", r.Findings[0].Reopened, r.Findings[1].Reopened)
	}
	if id, fix, ok := st.churn(2); !ok || id != "codex-2-1" || fix != "codex-1-1" {
		t.Errorf("churn = %q on %q %v, want codex-2-1 on codex-1-1", id, fix, ok)
	}
	if reason, done := st.stop(); !done || reason != "churn" {
		t.Errorf("stop = %q %v, want churn", reason, done)
	}
}

func TestNotRunReviewerIsNeverClean(t *testing.T) {
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{{Run: reviewerRun{Agent: "codex", Status: "not run", Retried: true}}})
	if reason, done := st.stop(); done {
		t.Errorf("a round nobody reviewed stopped as %q", reason)
	}
}

func TestHighInOnePackageThreeRoundsStops(t *testing.T) {
	st := newReviewFile("head", "head", nil)
	rounds := []quality.Finding{ // one unrelated HIGH per round, far apart in the same package
		finding("HIGH", "pkg/x/a.go", 20, "lock held across the model call"),
		finding("HIGH", "pkg/x/a.go", 140, "error dropped on the save path"),
		finding("HIGH", "pkg/x/b.go", 60, "span computed from the wrong side"),
	}
	for i, f := range rounds {
		st.addRound([]reviewReport{report("codex", f)})
		reason, done := st.stop()
		if want := i == 2; done != want {
			t.Fatalf("round %d: stop = %q %v, want done=%v", i+1, reason, done, want)
		}
	}
	if reason, _ := st.stop(); reason != "redesign" { // at round 3 an open HIGH is the redesign stop (D4), ahead of high-repeat
		t.Errorf("stop = %q, want redesign", reason)
	}
}

func TestClaimOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"nil deref when the list is empty", "Nil deref when list empty.", true},
		{"nil deref when the list is empty", "wrong exit code returned after a timeout", false},
		{"a b c", "a b c", false}, // no word of four letters or more: never the same issue
	} {
		if got := claimOverlap(c.a, c.b) >= claimOverlapMin; got != c.same {
			t.Errorf("claimOverlap(%q, %q) same = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}
