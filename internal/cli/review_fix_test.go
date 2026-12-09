package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/review"
	"github.com/edotau/claude-code/internal/verb"
)

func initReviewFixRepo(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("NO_COLOR", "1")
	cfgDir := filepath.Join(root, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.invalid"},
		{"add", "app.go"},
		{"commit", "-q", "-m", "seed"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return filepath.Join(cfgDir, "state"), repo
}

func seedReviewFixLedger(t *testing.T, stateDir, repo, patchID string, rounds int, findings []subagents.Finding) {
	t.Helper()
	var rs []subagents.ReviewRound
	for i := 1; i <= rounds; i++ {
		rs = append(rs, subagents.ReviewRound{
			N:         i,
			Verdict:   status.ReviewFixRequired,
			Reviewers: []subagents.ReviewerRun{{Step: "gpt-correctness", Status: status.ReviewerJudged}},
			Findings:  findings,
		})
	}
	ledger := review.Ledger{
		Review: subagents.Review{
			Schema: 1,
			ID:     ids.RunID("run-20261209T120000.000-010203"),
			Repo:   repo,
			Bar:    status.SeverityMedium,
			Rounds: rs,
		},
		PatchID: patchID,
	}
	if err := review.WriteLedger(stateDir, ledger); err != nil {
		t.Fatalf("WriteLedger: %v", err)
	}
}

func TestRunReviewFixDryRunReuseQueueCapAndMaxRoundDeferral(t *testing.T) {
	stateDir, repo := initReviewFixRepo(t)
	patchID := "0123456789abcdef0123456789abcdef01234567"
	findings := []subagents.Finding{
		{ID: "f-high", Severity: status.SeverityHigh, Resolution: status.ResolutionOpen, File: "app.go", Line: 1, Claim: "nil bug"},
		{ID: "f-med1", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "app.go", Line: 2, Claim: "long func"},
		{ID: "f-med2", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "app.go", Line: 3, Claim: "extra alloc"},
	}
	seedReviewFixLedger(t, stateDir, repo, patchID, 1, findings)

	runFix := func(args ...string) reviewFixReport {
		t.Helper()
		var out bytes.Buffer
		code := runReviewFix(t.Context(), args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &out})
		if code != verb.ExitOK {
			t.Fatalf("runReviewFix %v = %d\n%s", args, code, out.String())
		}
		var rep reviewFixReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode report: %v\n%s", err, out.String())
		}
		return rep
	}

	r1 := runFix("--repo", repo, "--dry-run", "--level", "MEDIUM", "--max-findings", "2", "--format", "json", patchID)
	if r1.Started || r1.PID != 0 || r1.Reused || len(r1.Actionable) != 2 {
		t.Fatalf("first dry-run = %+v, want created lane, 2 capped actionable, no worker", r1)
	}
	if st, ok, err := review.ReadLoopState(stateDir, patchID); err != nil || !ok || len(st.Open) != 2 {
		t.Fatalf("ReadLoopState = (%+v, ok=%v, err=%v), want 2 open", st, ok, err)
	}

	r2 := runFix("--repo", repo, "--dry-run", "--level", "MEDIUM", "--max-findings", "2", "--format", "json", patchID)
	if !r2.Reused || r2.Lane != r1.Lane {
		t.Fatalf("second dry-run = %+v, want reused lane %s", r2, r1.Lane)
	}

	// Once round >= maxIter, non-blocking MEDIUM findings defer to techdebt while HIGH remains actionable.
	seedReviewFixLedger(t, stateDir, repo, patchID, 3, findings)
	r3 := runFix("--repo", repo, "--dry-run", "--level", "MEDIUM", "--max-iter", "3", "--format", "json", patchID)
	if len(r3.Actionable) != 1 || r3.Actionable[0].ID != "f-high" || len(r3.DeferredTechdebt) != 2 {
		t.Fatalf("max-round partition = (actionable=%+v, deferred=%+v), want 1 HIGH actionable + 2 MEDIUM deferred",
			r3.Actionable, r3.DeferredTechdebt)
	}
}

func TestRunReviewFixOverlapGateDefaultOffAndOptIn(t *testing.T) {
	stateDir, repo := initReviewFixRepo(t)
	patchID := "fedcba9876543210fedcba9876543210fedcba98"
	findings := []subagents.Finding{
		{ID: "f-hit", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "app.go", Line: 1, Claim: "overlap"},
		{ID: "f-disjoint", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "other.go", Line: 2, Claim: "disjoint"},
	}
	seedReviewFixLedger(t, stateDir, repo, patchID, 1, findings)

	runFix := func(args ...string) reviewFixReport {
		t.Helper()
		var out bytes.Buffer
		code := runReviewFix(t.Context(), args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &out})
		if code != verb.ExitOK {
			t.Fatalf("runReviewFix %v = %d\n%s", args, code, out.String())
		}
		var rep reviewFixReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode report: %v\n%s", err, out.String())
		}
		return rep
	}

	off := runFix("--repo", repo, "--dry-run", "--next-files", "app.go", "--format", "json", patchID)
	if off.CheckOverlap || len(off.PromotedInline) != 0 || len(off.Actionable) != 2 {
		t.Fatalf("default check-overlap=false = %+v, want CheckOverlap=false, 0 promoted, 2 actionable", off)
	}

	on := runFix("--repo", repo, "--dry-run", "--check-overlap", "--next-files", "app.go", "--format", "json", patchID)
	if !on.CheckOverlap || len(on.PromotedInline) != 1 || on.PromotedInline[0].ID != "f-hit" ||
		len(on.Actionable) != 1 || on.Actionable[0].ID != "f-disjoint" || len(on.OverlappingFiles) != 1 || on.OverlappingFiles[0] != "app.go" {
		t.Fatalf("opt-in check-overlap=true = %+v, want f-hit promoted inline and f-disjoint left async", on)
	}
}
