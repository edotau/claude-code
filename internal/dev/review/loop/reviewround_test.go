package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/memory"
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
	body := []byte(strings.Repeat("line\n", 12))
	sibling := root + "-extra" // shares the root's name as a prefix
	main := t.TempDir()
	for _, d := range []string{sibling, filepath.Join(main, ".git", "worktrees", "w")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.RemoveAll(sibling) })
	ptr := "gitdir: " + filepath.Join(main, ".git", "worktrees", "w") + "\n"
	for f, data := range map[string][]byte{
		filepath.Join(sibling, "a.go"): body,
		filepath.Join(main, "a.go"):    body,
		filepath.Join(root, ".git"):    []byte(ptr),
	} {
		if err := os.WriteFile(f, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, cite := range []string{sibling + "/a.go:1", "/etc/hosts:1", filepath.Join(root, "..", "a.go") + ":1"} {
		if err := checkCite(root, cite); err == nil {
			t.Errorf("cite %q outside the repo was accepted", cite)
		}
	}
	for _, cite := range []string{filepath.Join(root, "a.go") + ":5", filepath.Join(main, "a.go") + ":5"} {
		if err := checkCite(root, cite); err != nil {
			t.Errorf("cite %q inside the repo or its main checkout: %v", cite, err)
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
	if reason, _ := st.stop(); reason != "handover" { // at round 3 an open HIGH is the handover stop (D4), ahead of high-repeat
		t.Errorf("stop = %q, want handover", reason)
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

// reply is one stubbed reviewer ask: its exit code, findings answer and reported tokens.
type reply struct {
	rc      int
	answer  string
	in, out int
}

func findingRow(file string, line int, sev, claim string) string {
	return fmt.Sprintf(`{"file":%q,"line":%d,"severity":%q,"claim":%q}`, file, line, sev, claim)
}

func findingsAnswer(rows ...string) string { return `{"findings":[` + strings.Join(rows, ",") + `]}` }

// stubReviewers answers every review ask through fn(agent); fn runs in the reviewers' goroutines.
func stubReviewers(t *testing.T, fn func(agent string) reply) {
	t.Helper()
	orig := reviewAskCmd
	t.Cleanup(func() { reviewAskCmd = orig })
	reviewAskCmd = func(_ context.Context, args []string, w io.Writer) int {
		r := fn(args[slices.Index(args, "--agent")+1])
		if r.rc != 0 {
			return r.rc
		}
		data, _ := json.Marshal(map[string]any{"schema": 1, "status": "ok", "agent": "codex", "answer": r.answer,
			"usage": map[string]int{"input_tokens": r.in, "output_tokens": r.out}})
		_, _ = w.Write(data)
		return 0
	}
}

// recordRound runs recordDiffRound for the named reviewers on a fresh saved ledger and a non-empty diff.
func recordRound(t *testing.T, agents ...string) (reviewFile, wire.Usage) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	st := newReviewFile("head", "head", nil)
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	rs := make([]Reviewer, len(agents))
	for i, a := range agents {
		rs[i] = Reviewer{Agent: a}
	}
	diff := []byte("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n")
	none := make(map[string][]Reviewer, len(rs)) // no fallback routes: a failed reviewer must not reach the real roster
	for _, r := range rs {
		none[reviewerKey(r)] = []Reviewer{}
	}
	got, usage, err := recordDiffRound(context.Background(), rs, st, diff, "", nil, ReviewOptions{Fallbacks: none})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rounds) != 1 {
		t.Fatalf("rounds = %d, want 1", len(got.Rounds))
	}
	return got, usage
}

// One agent run twice keeps distinct finding ids (+N), reviewers keep their order and the usage is summed.
func TestRecordDiffRoundIDsOrderAndUsage(t *testing.T) {
	var codexCalls atomic.Int32
	stubReviewers(t, func(agent string) reply {
		if agent == "gemini" {
			return reply{answer: findingsAnswer(findingRow("g.go", 5, "MEDIUM", "gemini sees a leaked goroutine in the pool")), in: 20, out: 3}
		}
		n := codexCalls.Add(1)
		return reply{answer: findingsAnswer(findingRow(fmt.Sprintf("c%d.go", n), 10, "HIGH",
			fmt.Sprintf("codex defect number %d is a distinct unrelated problem", n))), in: 10, out: 2}
	})
	st, usage := recordRound(t, "codex", "gemini", "codex")
	r := st.Rounds[0]
	var agents, runIDs, ids []string
	for _, v := range r.Reviewers {
		agents, runIDs = append(agents, v.Agent), append(runIDs, v.ID)
	}
	for _, f := range r.Findings {
		ids = append(ids, f.ID)
	}
	if !slices.Equal(agents, []string{"codex", "gemini", "codex"}) || !slices.Equal(runIDs, []string{"", "", "codex+3"}) {
		t.Errorf("reviewers = %v ids %v, want codex gemini codex with the second codex as codex+3", agents, runIDs)
	}
	if slices.Sort(ids); !slices.Equal(ids, []string{"codex+3-1-1", "codex-1-1", "gemini-1-1"}) {
		t.Errorf("finding ids = %v, want one per reviewer instance", ids)
	}
	if usage.InputTokens != 40 || usage.OutputTokens != 7 {
		t.Errorf("usage = %+v, want 40 in and 7 out summed over the three asks", usage)
	}
}

// The same issue raised by two reviewers is recorded once, on the first reviewer, naming the other.
func TestRecordDiffRoundCrossReviewerDedup(t *testing.T) {
	stubReviewers(t, func(string) reply {
		return reply{answer: findingsAnswer(findingRow("a.go", 10, "HIGH", "nil deref when the list is empty and cold"))}
	})
	st, _ := recordRound(t, "codex", "gemini")
	r := st.Rounds[0]
	if len(r.Findings) != 1 || r.Findings[0].ID != "codex-1-1" || !strings.Contains(r.Findings[0].Claim, "also: gemini") {
		t.Fatalf("findings = %+v, want the one codex finding naming gemini", r.Findings)
	}
	if len(r.Reviewers) != 2 {
		t.Errorf("reviewers = %+v, want both recorded", r.Reviewers)
	}
}

// A reviewer that fails both tries is "not run": beside a clean reviewer the round is not clean.
func TestRecordDiffRoundFailedReviewerIsNotClean(t *testing.T) {
	stubReviewers(t, func(agent string) reply {
		if agent != "codex" {
			return reply{rc: 1}
		}
		return reply{answer: findingsAnswer()}
	})
	st, _ := recordRound(t, "codex", "gemini")
	r := st.Rounds[0]
	if r.Reviewers[0].Status != "completed" || r.Reviewers[1].Status != "not run" || !r.Reviewers[1].Retried {
		t.Fatalf("reviewers = %+v, want codex completed and second reviewer not run after retry", r.Reviewers)
	}
	if r.clean(st.Bar) {
		t.Error("round with a not-run reviewer reads clean")
	}
	if reason, done := st.stop(); done {
		t.Errorf("stop = %q, want the review to continue", reason)
	}
}

// The report is wrapped to the width, keeps inline code spans whole, and FormatMarkdown leaves it unchanged.
func TestWriteReviewReportWrapsAndIsIdempotent(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	const span = "`call foo(a, b)`"
	claim := strings.Repeat("lorem "+span+" ipsum ", 12)
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 3, claim))})
	path, err := writeReviewReport(&st)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if strings.Count(got, "\n") <= strings.Count(st.markdown(), "\n") {
		t.Error("the long finding line was not wrapped")
	}
	for line := range strings.SplitSeq(got, "\n") {
		if n := utf8.RuneCountInString(line); n > mdlint.Width {
			t.Errorf("line of %d runes exceeds %d: %q", n, mdlint.Width, line)
		}
	}
	if n := strings.Count(got, span); n != 12 {
		t.Errorf("code span kept whole %d times, want 12", n)
	}
	if again := memory.FormatMarkdown(got); again != got {
		t.Errorf("FormatMarkdown changed the written report:\n%s", again)
	}
	fenced := got + "```\n" + strings.Repeat("x  ", 80) + "\n```\n" // a fence's bytes pass untouched
	if memory.FormatMarkdown(fenced) != fenced {
		t.Error("FormatMarkdown rewrote fenced bytes")
	}
}

func TestCheckCiteToleratesTrailingRationaleAndChurnSkipsLow(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(strings.Repeat("line\n", 20)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cite := range []string{
		"a.go:5 — already guarded by caller",
		"a.go:5 because b.go:12 handles it",
	} {
		if err := checkCite(root, cite); err != nil {
			t.Errorf("checkCite(%q) failed: %v", cite, err)
		}
	}
	st := newReviewFile("head", "head", nil)
	st.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 10, "nil deref on empty slice"))})
	if err := st.resolve(root, "codex-1-1", "fix", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.recordFix("codex-1-1", fixSpan{File: "a.go", Start: 8, End: 14}); err != nil {
		t.Fatal(err)
	}
	st.addRound([]reviewReport{report("codex", finding("LOW", "a.go", 10, "rename local variable"))})
	if _, _, churn := st.churn(2); churn {
		t.Error("LOW finding inside prior fix span triggered churn")
	}
}

func TestCarryPriorFindingsReloadsAndPropagatesError(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	prev := newReviewFile("head", "head", nil)
	prev.addRound([]reviewReport{report("codex", finding("HIGH", "a.go", 3, "stale bug"))})
	if err := prev.save(); err != nil {
		t.Fatal(err)
	}
	staleSnapshot := prev // captured before concurrent resolution on disk
	if err := prev.resolve(t.TempDir(), "codex-1-1", "fix", ""); err != nil {
		t.Fatal(err)
	}
	if err := prev.save(); err != nil {
		t.Fatal(err)
	}
	var resolved reviewRound
	if err := carryPriorFindings(&resolved, "other-ledger", staleSnapshot); err != nil {
		t.Fatalf("carryPriorFindings reload: %v", err)
	}
	if len(resolved.Findings) != 0 {
		t.Fatalf("findings = %+v, want resolved finding excluded", resolved.Findings)
	}
	var empty reviewRound
	if err := carryPriorFindings(&empty, "other-ledger", reviewFile{}); err != nil {
		t.Fatalf("empty previous id errored: %v", err)
	}
	assertSettledNotCarried(t)
	if err := os.Remove(filepath.Join(reviewDir(), prev.ID+".json")); err != nil {
		t.Fatal(err)
	}
	var missing reviewRound
	err := carryPriorFindings(&missing, "other-ledger", staleSnapshot)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "reload prior review") {
		t.Fatalf("missing prior ledger err = %v, want wrapped ErrNotExist with reload message", err)
	}
}

// assertSettledNotCarried checks a reloaded ledger drops findings settled by ID or by sameIssue, keeping the rest.
func assertSettledNotCarried(t *testing.T) {
	t.Helper()
	settled := newReviewFile("head", "head", nil)
	settled.addRound([]reviewReport{report("codex",
		finding("HIGH", "b.go", 4, "settled bug"),
		finding("HIGH", "c.go", 7, "nil deref when the cache is empty"),
		finding("HIGH", "d.go", 9, "open race on shared counter"))})
	byID := settled.Rounds[0].Findings[0] // matches by ID only: other fields differ
	byID.File, byID.Claim = "zz.go", "unrelated wording entirely"
	byIssue := settled.Rounds[0].Findings[1] // matches by sameIssue only: distinct ID
	byIssue.ID = "prior-9-9"
	settled.Settled = []roundFinding{byID, byIssue}
	if err := settled.save(); err != nil {
		t.Fatal(err)
	}
	var skipped reviewRound
	if err := carryPriorFindings(&skipped, "other-ledger", settled); err != nil {
		t.Fatalf("settled reload: %v", err)
	}
	if len(skipped.Findings) != 1 || skipped.Findings[0].File != "d.go" {
		t.Fatalf("findings = %+v, want only the unsettled d.go finding carried", skipped.Findings)
	}
}
