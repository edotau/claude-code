package wthook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// fixNowEnv is a main interactive session with a fresh failure log; it returns the session's checkout.
func fixNowEnv(t *testing.T) string {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "")
	t.Setenv(proc.DispatchDepthEnv, "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	t.Setenv(fixNowIdleEnv, "")
	return hosttest.Repo(t)
}

func reportFail(t *testing.T, kind worktree.FailureKind, subject string) string {
	t.Helper()
	if _, err := worktree.ReportFailure(worktree.FailuresDir(), worktree.Failure{Kind: kind, Subject: subject, Summary: "boom"}); err != nil {
		t.Fatal(err)
	}
	return worktree.FailureID(kind, subject)
}

// TestFixNowModesOnce: idle text at Stop, present text after a prompt, once per session with no plain repeat.
func TestFixNowModesOnce(t *testing.T) {
	cwd := fixNowEnv(t)
	id := reportFail(t, worktree.FailAudit, "x")
	spawned, old := 0, fixNowSpawn
	fixNowSpawn = func(string, []string) bool { spawned++; return true }
	t.Cleanup(func() { fixNowSpawn = old })
	idle := FixNow(&core.Input{SessionID: "sB", CWD: cwd})
	if want := "fix-now: dispatched " + id + " to claude in lane fixnow-" + id[:7] + "; retry queued after a DONE hand-back"; idle.Decision != core.Allow || idle.Context != want || spawned != 1 {
		t.Fatalf("idle stop = %+v (spawned %d), want allow with %q", idle, spawned, want)
	}
	if again := FixNow(&core.Input{SessionID: "sB", CWD: cwd}); again.Decision != core.Allow {
		t.Fatalf("second stop = %+v, want nothing (once per session)", again)
	}
	if next := Busy(&core.Input{SessionID: "sB", CWD: cwd, Prompt: "ok"}); strings.Contains(next.Context, "audit x") &&
		!strings.Contains(next.Context, "[claimed by") { // a dispatched failure may show as claimed, never as a new directive
		t.Fatalf("prompt after the stop = %q, want no plain repeat of x", next.Context)
	}
	reportFail(t, worktree.FailLaneGate, "y")
	present := Busy(&core.Input{SessionID: "sA", CWD: cwd, Prompt: "hello"})
	if !strings.Contains(present.Context, "fix now: lane_gate y") || !strings.Contains(present.Context, "give the owner options") ||
		strings.Contains(present.Context, "fix now: audit x") {
		t.Fatalf("present prompt = %q, want only y's present directive", present.Context)
	}
}

// TestFixNowClaimedGetsNothing: a claimed entry is never a directive.
func TestFixNowClaimedGetsNothing(t *testing.T) {
	cwd := fixNowEnv(t)
	if _, err := worktree.ClaimFailure(worktree.FailuresDir(), reportFail(t, worktree.FailContract, "z"), "peer"); err != nil {
		t.Fatal(err)
	}
	if got := FixNow(&core.Input{SessionID: "sC", CWD: cwd}); strings.Contains(got.Context, "dispatched") {
		t.Fatalf("claimed stop = %+v, want no directive", got)
	}
}

// TestFixNowLeafGetsNothing: a subagent payload or a dispatched process never gets the directive.
func TestFixNowLeafGetsNothing(t *testing.T) {
	cwd := fixNowEnv(t)
	reportFail(t, worktree.FailLaneGate, "lane")
	if got := FixNow(&core.Input{SessionID: "sL", CWD: cwd, AgentID: "a1"}); got.Decision != core.Allow {
		t.Fatalf("subagent stop = %+v, want nothing", got)
	}
	codex := core.ParseInputFor(strings.NewReader(`{"session_id":"sX","cwd":"`+cwd+`"}`), core.AgentCodex)
	if got := FixNow(codex); got.Decision != core.Allow {
		t.Fatalf("codex stop = %+v, want nothing", got)
	}
	t.Setenv(proc.DispatchIDEnv, "job")
	if got := FixNow(&core.Input{SessionID: "sL", CWD: cwd}); got.Decision != core.Allow {
		t.Fatalf("dispatched stop = %+v, want nothing", got)
	}
}

// TestFixNowThirdDeliveryIsPlainNotice: after DirectiveMax unclaimed deliveries a prompt gets the plain notice once.
func TestFixNowThirdDeliveryIsPlainNotice(t *testing.T) {
	cwd := fixNowEnv(t)
	id := reportFail(t, worktree.FailAudit, "spent")
	offer := filepath.Join(worktree.FailuresDir(), "claims", id+".offer")
	if err := os.MkdirAll(filepath.Dir(offer), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(offer, []byte(`{"sessions":["s1","s2"],"time":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := worktree.FailuresSinceWithin(worktree.FailuresDir(), "s3", 10, time.Minute); err != nil { // the cursor's own notice is spent
		t.Fatal(err)
	}
	if got := FixNow(&core.Input{SessionID: "s3", CWD: cwd}); got.Decision != core.Allow {
		t.Fatalf("stop after two deliveries = %+v, want nothing", got)
	}
	got := Busy(&core.Input{SessionID: "s3", CWD: cwd, Prompt: "hi"}).Context
	if strings.Contains(got, "fix now") || !strings.Contains(got, "failure audit spent") || !strings.Contains(got, "claim: claude-code failures claim "+id) {
		t.Fatalf("third delivery = %q, want the plain notice and claim", got)
	}
	if again := Busy(&core.Input{SessionID: "s3", CWD: cwd, Prompt: "hi"}).Context; strings.Contains(again, "spent") {
		t.Fatalf("fourth delivery = %q, want nothing", again)
	}
	if un, _ := worktree.UnclaimedDirectives(t.Context(), worktree.FailuresDir()); len(un) != 1 {
		t.Fatalf("unclaimed directives = %d, want 1 for the doctor row", len(un))
	}
}

func TestFixNowMissingLogLeavesFailuresDirUntouched(t *testing.T) {
	cwd := fixNowEnv(t)
	if got := FixNow(&core.Input{SessionID: "s1", CWD: cwd}); got.Decision != core.Allow || got.Stderr != "" {
		t.Fatalf("empty FixNow = %+v", got)
	}
	if _, _, err := worktree.FailuresSinceWithin(worktree.FailuresDir(), "s1", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(worktree.FailuresDir()); !os.IsNotExist(err) {
		t.Fatalf("missing log created %s: %v", worktree.FailuresDir(), err)
	}
}
