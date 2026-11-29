package ask

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/contract"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// openSaved opens and saves contract d-1 for f.
func openSaved(t *testing.T, f contract.Facts, dir, scope string) contract.Contract {
	t.Helper()
	c, ps, err := openContract(contractOpen{
		Scope: contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}, Lane: "l"},
		Owner: contract.Party{Role: contract.RoleOwner, Agent: "pi"}, Limits: contract.Limits{Depth: 1, Leaves: 1},
		Facts: f, Dispatch: "d-1", Dir: dir, ProxyScope: scope})
	if len(ps) > 0 || err != nil {
		t.Fatal(ps, err)
	}
	return c
}

// scratchFile writes dir/name under a scratch config dir that this test now uses.
func scratchFile(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestOpenContractObservesLaneAndProxy: a plain dir is no lane, a scope file passes proxy; abandon fails it.
func TestOpenContractObservesLaneAndProxy(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, scope := t.TempDir(), scratchFile(t, filepath.Join(paths.StateDir(), "proxy", "scopes"), "g.json")
	c := openSaved(t, contract.Facts{Lane: true, ScopedProxy: true}, dir, scope)
	got := [][2]string{}
	for _, r := range c.Records {
		got = append(got, [2]string{string(r.Term), string(r.Verdict) + " " + r.Evidence})
	}
	want := [][2]string{{"lane", "fail " + missAbsent}, {"proxy", "pass " + scope}}
	if !reflect.DeepEqual(got, want) || c.State() != contract.StateWorking {
		t.Fatalf("state %s, open records %v; want working, %v", c.State(), got, want)
	}
	if a, err := abandonContract("d-1", "d-1", contract.ReasonCancelled); err != nil || a.State() != contract.StateFailed {
		t.Fatalf("abandon: state %s, %v; want failed", a.State(), err)
	}
}

// TestStartAndSettleAsk: startAsk opens a working contract; settleHeld with no gate and no hand-back fails it on term.
func TestStartAndSettleAsk(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	o := &contractOpen{
		Scope:  contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}},
		Owner:  contract.Party{Role: contract.RoleOwner, Agent: "pi"},
		Limits: contract.Limits{Depth: 1, Leaves: 1}}
	ctx := withContract(context.Background(), o)
	rec := agent.Record{ID: "d-9", Status: wire.StatusOK, Time: time.Now()}
	if err := startAsk(ctx, nil, &rec); err != nil {
		t.Fatal(err)
	}
	if c, err := contract.Load("d-9"); err != nil || c.State() != contract.StateWorking {
		t.Fatalf("after start: %v, %v; want working", c.State(), err)
	}
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	settleHeld(ctx, &agent.Prepared{Record: rec}, wire.Result{Status: wire.StatusOK}, nil)
	if c, err := contract.Load("d-9"); err != nil || c.State() != contract.StateFailed || c.Failed != contract.ReasonTerm {
		t.Fatalf("after settle: %v %q, %v; want failed term", c.State(), c.Failed, err)
	}
}

// TestRetryTakesOverContract: a plain --retry of a dead holder takes its working contract instead of opening one.
func TestRetryTakesOverContract(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	openSaved(t, contract.Facts{}, "", "")
	old := agent.Record{ID: "d-1", Status: wire.StatusStalled, Time: time.Now()}
	if err := old.Save(); err != nil {
		t.Fatal(err)
	}
	o := &contractOpen{Scope: contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}},
		Owner: contract.Party{Role: contract.RoleOwner, Agent: "pi"}, Limits: contract.Limits{Depth: 1, Leaves: 1}}
	ctx := agent.WithRetried(withContract(t.Context(), o), agent.Retried{ID: "d-1"})
	rec := agent.Record{ID: "d-2", Time: time.Now()}
	if err := startAsk(ctx, nil, &rec); err != nil {
		t.Fatal(err)
	}
	c, err := contract.Load("d-1")
	if err != nil || !reflect.DeepEqual(c.Holders, []string{"d-1", "d-2"}) || c.State() != contract.StateWorking {
		t.Fatalf("contract d-1: holders %v state %s, %v; want [d-1 d-2] working", c.Holders, c.State(), err)
	}
	if _, err := contract.Load("d-2"); err == nil {
		t.Fatal("retry opened a second contract d-2")
	}
	if got := heldID(rec); got != "d-1" {
		t.Fatalf("heldID(d-2) = %q, want d-1", got)
	}
}

// TestRetryTakeOverRefusesCancelled: a plain --retry of a cancelled holder leaves its contract and marker alone.
func TestRetryTakeOverRefusesCancelled(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	openSaved(t, contract.Facts{}, "", "")
	old := agent.Record{ID: "d-1", Status: wire.StatusStalled, FailKind: agent.FailCancelled, Time: time.Now()}
	if err := old.Save(); err != nil {
		t.Fatal(err)
	}
	o := &contractOpen{Scope: contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}},
		Owner: contract.Party{Role: contract.RoleOwner, Agent: "pi"}, Limits: contract.Limits{Depth: 1, Leaves: 1}}
	ctx := agent.WithRetried(withContract(t.Context(), o), agent.Retried{ID: "d-1"})
	if took, err := retryTakeOver(ctx, "d-2"); took || err != nil {
		t.Fatalf("retryTakeOver of a cancelled holder = %v, %v; want false, nil", took, err)
	}
	if c, err := contract.Load("d-1"); err != nil || !reflect.DeepEqual(c.Holders, []string{"d-1"}) {
		t.Fatalf("contract d-1 holders %v, %v; want [d-1]", c.Holders, err)
	}
	if _, err := os.Stat(agent.WatchMarker("resumed", "d-1")); err == nil {
		t.Fatal("a refused takeover left a resumed marker")
	}
}

// TestRetryRollbackAndCrashRecovery: a failed spawn rolls the takeover back; a crash is retaken by the next retry.
func TestRetryRollbackAndCrashRecovery(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	openSaved(t, contract.Facts{}, "", "")
	for _, id := range []string{"d-1", "d-2", "d-3"} {
		if err := (&agent.Record{ID: id, Status: wire.StatusStalled, Time: time.Now()}).Save(); err != nil {
			t.Fatal(err)
		}
	}
	o := &contractOpen{Scope: contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}},
		Owner: contract.Party{Role: contract.RoleOwner, Agent: "pi"}, Limits: contract.Limits{Depth: 1, Leaves: 1}}
	retry := func(from string) context.Context {
		return agent.WithRetried(withContract(t.Context(), o), agent.Retried{ID: from})
	}
	step := func(ctx context.Context, id string, rollback bool, want ...string) {
		t.Helper()
		if rollback {
			rollbackRetry(ctx, id)
		} else if err := startAsk(ctx, nil, &agent.Record{ID: id}); err != nil {
			t.Fatal(err)
		}
		if c, err := contract.Load("d-1"); err != nil || !reflect.DeepEqual(c.Holders, want) {
			t.Fatalf("%s rollback=%v: holders %v, %v; want %v", id, rollback, c.Holders, err, want)
		}
	}
	step(retry("d-1"), "d-2", false, "d-1", "d-2")
	step(retry("d-1"), "d-2", true, "d-1")
	if _, err := os.Stat(agent.WatchMarker("resumed", "d-1")); err == nil {
		t.Fatal("resumed marker survived the rollback")
	}
	step(retry("d-1"), "d-2", false, "d-1", "d-2") // d-2 then crashes: no rollback
	step(retry("d-2"), "d-3", false, "d-1", "d-3")
}

// A --recover adopted with no contract: a failed spawn or a refused contract open still rolls the adoption back.
func TestRecoverRollbackWithoutContract(t *testing.T) {
	for _, viaStart := range []bool{false, true} {
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		from := agent.NewRecord("t", agent.RunOptions{Prompt: "x"}, time.Now().Add(-time.Minute))
		from.Status = "error"
		if err := from.Save(); err != nil {
			t.Fatal(err)
		}
		recoverCtx := func() context.Context {
			return agent.WithRetried(context.WithValue(t.Context(), recoverKey{}, &recoverClaim{from: from.ID}), agent.Retried{ID: from.ID})
		}
		ctx := recoverCtx()
		if err := claimRecover(ctx); err != nil {
			t.Fatal(err)
		}
		if finishRecover(ctx, "d-2"); recoverOf(ctx).err != nil {
			t.Fatal(recoverOf(ctx).err)
		}
		if won, adopted := agent.ResumedAs(from.ID); won != "d-2" || !adopted {
			t.Fatalf("fixture: resumed as %q adopted %v", won, adopted)
		}
		if viaStart { // the refused open: a fleet parent that does not exist
			o := &contractOpen{Scope: contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.go"}},
				Owner: contract.Party{Role: contract.RoleFleet, Agent: "pi"}, Limits: contract.Limits{Depth: 1, Leaves: 1}, Parent: "no-such"}
			if err := startAsk(withContract(ctx, o), nil, &agent.Record{ID: "d-2"}); err == nil {
				t.Fatal("startAsk under a missing fleet parent succeeded")
			}
		} else {
			rollbackRetry(ctx, "d-2")
		}
		if won, adopted := agent.ResumedAs(from.ID); adopted {
			t.Fatalf("viaStart=%v: adoption by %q survived the failed start", viaStart, won)
		}
		if err := claimRecover(recoverCtx()); err != nil {
			t.Fatalf("viaStart=%v: holder not resumable after rollback: %v", viaStart, err)
		}
	}
}

// TestSettleContractFailsOnRedGate: a red gate fails the saved contract (reason term); the rest pass.
func TestSettleContractFailsOnRedGate(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	openSaved(t, contract.Facts{}, "", "")
	one := 1
	got, err := settleContract("d-1", "d-1", contractReturn{End: endFinished, Gate: &worktree.GateRun{Exit: &one},
		Verify:   &wire.VerifyResult{Exit: 0},
		Handback: &wire.Handback{Status: "DONE", Summary: "s", Unfixed: []string{}},
		Tests:    contract.TestsJudged, Method: contract.MethodSolo, Report: completeReport(t, "r.md")})
	if err != nil {
		t.Fatal(err)
	}
	if got.State() != contract.StateFailed || got.Failed != contract.ReasonTerm ||
		!reflect.DeepEqual(got.Unmet(), []contract.Term{contract.TermGate}) {
		t.Fatalf("state %s failed %q unmet %v; want failed, term, [gate]", got.State(), got.Failed, got.Unmet())
	}
}

func TestContractRefusalsAndDeadlineEnd(t *testing.T) {
	if err := contractHostCheck(&askFlags{contract: &contractOpen{}, host: "box"}); err == nil {
		t.Fatal("contract with --host accepted")
	}
	if err := planTaskCheck(&askFlags{planTask: "Phase 1", job: "j-1"}); err == nil {
		t.Fatal("--plan-task with --job accepted")
	}
	if got := runEndOf(wire.Result{}, context.DeadlineExceeded); got != endDeadline {
		t.Fatalf("runEndOf = %q", got)
	}
}

func completeReport(t *testing.T, name string) string {
	t.Helper()
	p := scratchFile(t, paths.MemorySubDir("reports"), name)
	var body strings.Builder
	for _, field := range contract.ReportFields() {
		body.WriteString("## ")
		body.WriteString(field)
		body.WriteByte('\n')
		if field == "Gross production lines added and deleted" {
			body.WriteString("Added: 0\nDeleted: 0\nScratch: 1 added (not production).\n")
		} else {
			body.WriteString("Proof or an explicit reason this does not apply.\n")
		}
	}
	if err := os.WriteFile(p, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReportTermChecksRecordedAndRequestedFields(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Now()
	recorded := completeReport(t, "recorded.md")
	requested := scratchFile(t, paths.MemorySubDir("reports"), "requested.md")
	c := contract.Contract{Scope: contract.Scope{Report: requested}}
	if got := reportRecord(c, recorded, now); got.Verdict != contract.VerdictFail {
		t.Fatal("incomplete requested report passed", got)
	}
	completeReport(t, "requested.md")
	if got := reportRecord(c, recorded, now); got.Verdict != contract.VerdictPass || got.Evidence != recorded {
		t.Fatal("complete reports did not pass with recorded evidence", got)
	}
	if err := os.WriteFile(recorded, []byte("# DONE\nA file exists, but no reporting fields."), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := reportRecord(c, recorded, now); got.Verdict != contract.VerdictFail {
		t.Fatal("incomplete Go-recorded report passed", got)
	}
	if err := os.Remove(requested); err != nil {
		t.Fatal(err)
	}
	if got := reportRecord(c, completeReport(t, "recorded.md"), now); got.Verdict != contract.VerdictFail {
		t.Fatal("missing requested report passed", got)
	}
}

func TestRequestedReportOutsideBankAndReadLimit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	filed := completeReport(t, "filed.md")
	body, err := os.ReadFile(filed)
	if err != nil {
		t.Fatal(err)
	}
	requested := filepath.Join(t.TempDir(), "requested.md")
	if err := os.WriteFile(requested, body, 0o600); err != nil {
		t.Fatal(err)
	}
	c := contract.Contract{Scope: contract.Scope{Report: requested}}
	if got := reportRecord(c, filed, time.Now()); got.Verdict != contract.VerdictPass {
		t.Fatal(got)
	}
	if got := reportOf(agent.Record{ID: "missing"}, c); got != requested {
		t.Fatal(got)
	}
	if got := reportRecord(c, requested, time.Now()); got.Verdict != contract.VerdictPass {
		t.Fatal(got)
	}
	if err := os.WriteFile(requested, bytes.Repeat([]byte("x"), 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readReport(requested); err == nil {
		t.Fatal("unbounded report read")
	}
}
