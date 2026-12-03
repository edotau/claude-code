package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/agent/wire"
)

// fakeLoop scripts the planner's answers and each part's status; it records every run call.
type fakeLoop struct {
	plans   []loopPlan
	planned int
	status  func(id string, retry bool) string
	runs    []string // "<id>" or "<id>+retry" per part run
}

func (f *fakeLoop) cfg(out *bytes.Buffer, rounds int) loopCfg {
	return loopCfg{Rounds: rounds, Planner: "claude", Out: out, Log: out,
		plan: func(context.Context, string, string) (loopPlan, wire.Usage, error) {
			p := f.plans[min(f.planned, len(f.plans)-1)]
			f.planned++
			return p, wire.Usage{InputTokens: 1}, nil
		},
		run: func(_ context.Context, _ int, parts []loopPart, retry bool, emit func(wire.Envelope)) {
			for _, p := range parts {
				tag := p.ID
				if retry {
					tag += "+retry"
				}
				f.runs = append(f.runs, tag)
				st, ran := wire.StatusOK, "codex"
				if f.status != nil {
					st = f.status(p.ID, retry)
				}
				if retry {
					ran = "claude"
				}
				emit(wire.Envelope{Status: st, TaskID: p.ID, DispatchID: "d-" + tag, Agent: ran, Answer: "ans " + p.ID})
			}
		}}
}

func parts(ids ...string) loopPlan {
	var p loopPlan
	for _, id := range ids {
		p.Parts = append(p.Parts, loopPart{ID: id, Prompt: "do " + id})
	}
	return p
}

var planDone = loopPlan{Done: true, Summary: "all done"}

func loopTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
}

// Two planned rounds then done: both rounds run, exit 0, state holds both.
func TestLoopTwoRoundsThenDone(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a", "b"), parts("c"), planDone}}
	var out bytes.Buffer
	st := newLoopFile("goal")
	if rc := runLoop(context.Background(), f.cfg(&out, 4), st); rc != 0 {
		t.Fatalf("exit %d, want 0\n%s", rc, out.String())
	}
	got, err := loadLoop(st.ID)
	if err != nil || len(got.Rounds) != 2 || got.Reason != loopDone || got.Summary != "all done" {
		t.Fatalf("state = %+v, %v", got, err)
	}
}

// A failed part is retried once on claude and succeeds; without retryFailed it stays "error" and the loop never ends 0.
func TestLoopFailedPartRetriedOnClaude(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), planDone}, status: func(_ string, retry bool) string {
		if retry {
			return wire.StatusOK
		}
		return wire.StatusStalled
	}}
	var out bytes.Buffer
	st := newLoopFile("goal")
	if rc := runLoop(context.Background(), f.cfg(&out, 4), st); rc != 0 {
		t.Fatalf("exit %d, want 0\n%s", rc, out.String())
	}
	got, _ := loadLoop(st.ID)
	r := got.Rounds[0].Parts[0]
	if strings.Join(f.runs, ",") != "a,a+retry" || !r.Retried || r.Status != wire.StatusOK || len(r.Dispatches) != 2 {
		t.Fatalf("runs %v, result %+v", f.runs, r)
	}
}

// A part that fails on the retry too is needs_main: exit 1 and one line naming it.
func TestLoopPartFailingTwiceNeedsMain(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), planDone}, status: func(string, bool) string { return wire.StatusError }}
	var out bytes.Buffer
	if rc := runLoop(context.Background(), f.cfg(&out, 4), newLoopFile("goal")); rc != 1 {
		t.Fatalf("exit %d, want 1", rc)
	}
	if !strings.Contains(out.String(), "needs main: a\td-a,d-a+retry\tdo a") {
		t.Fatalf("output lacks the needs-main line:\n%s", out.String())
	}
}

// A typed model keeps a failed part where it is: no claude retry, reported as needs_main.
func TestLoopTypedModelIsNotMoved(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), planDone}, status: func(string, bool) string { return wire.StatusError }}
	var out bytes.Buffer
	cfg := f.cfg(&out, 4)
	cfg.TypedModel = true
	if rc := runLoop(context.Background(), cfg, newLoopFile("goal")); rc != 1 || len(f.runs) != 1 {
		t.Fatalf("exit %d, runs %v: want 1 and a single run", rc, f.runs)
	}
}

// Overlapping owns refuse the round before any part runs.
func TestLoopOverlappingOwnsRefused(t *testing.T) {
	loopTestEnv(t)
	p := parts("a", "b")
	p.Parts[0].Owns, p.Parts[1].Owns = []string{"/r/x"}, []string{"/r/x/y.go"}
	f := &fakeLoop{plans: []loopPlan{p}}
	var out bytes.Buffer
	if rc := runLoop(context.Background(), f.cfg(&out, 4), newLoopFile("goal")); rc != 1 || len(f.runs) != 0 {
		t.Fatalf("exit %d, runs %v: want 1 and none\n%s", rc, f.runs, out.String())
	}
	if !strings.Contains(out.String(), "both own") {
		t.Fatalf("no overlap message:\n%s", out.String())
	}
}

// The round cap exits 4 with state; --loop-resume's state continues from the next round (it fails without loadLoop and the saved rounds).
func TestLoopRoundCapThenResume(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), parts("b"), planDone}}
	var out bytes.Buffer
	st := newLoopFile("goal")
	if rc := runLoop(context.Background(), f.cfg(&out, 1), st); rc != 4 {
		t.Fatalf("exit %d, want 4\n%s", rc, out.String())
	}
	if !strings.Contains(out.String(), "--loop-resume "+st.ID) {
		t.Fatalf("no resume command:\n%s", out.String())
	}
	saved, err := loadLoop(st.ID)
	if err != nil || len(saved.Rounds) != 1 {
		t.Fatalf("saved = %+v, %v", saved, err)
	}
	if rc := runLoop(context.Background(), f.cfg(&out, 2), saved); rc != 0 {
		t.Fatalf("resume exit %d, want 0\n%s", rc, out.String())
	}
	if got, _ := loadLoop(st.ID); len(got.Rounds) != 2 || strings.Join(f.runs, ",") != "a,b" {
		t.Fatalf("rounds %d, runs %v: resume must not re-run round 1", len(got.Rounds), f.runs)
	}
}

// An interrupted round's unfinished parts are re-run on resume, and only those.
func TestLoopResumeRerunsOnlyUnfinishedParts(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{planDone}}
	st := newLoopFile("goal")
	st.Rounds = []loopRound{{N: 1, Parts: []loopResult{
		{Part: loopPart{ID: "a", Prompt: "do a"}, Status: wire.StatusOK},
		{Part: loopPart{ID: "b", Prompt: "do b"}, Status: wire.StatusError, Kind: "canceled"}}}}
	var out bytes.Buffer
	if rc := runLoop(context.Background(), f.cfg(&out, 2), st); rc != 0 || strings.Join(f.runs, ",") != "b" {
		t.Fatalf("exit %d, runs %v: want 0 and only b", rc, f.runs)
	}
}

// Identical plans in two rounds stop the loop instead of spending another round.
func TestLoopIdenticalPlansStopNoProgress(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), parts("a"), planDone}}
	var out bytes.Buffer
	st := newLoopFile("goal")
	if rc := runLoop(context.Background(), f.cfg(&out, 4), st); rc != 1 || len(f.runs) != 1 {
		t.Fatalf("exit %d, runs %v: want 1 and one run", rc, f.runs)
	}
	if got, _ := loadLoop(st.ID); got.Reason != loopNoProgress {
		t.Fatalf("reason %q", got.Reason)
	}
}

// A named non-claude planner under --fallback none fails and is never asked on claude.
func TestLoopPlannerNotMovedUnderFallbackNone(t *testing.T) {
	loopTestEnv(t)
	var asked []string
	var out bytes.Buffer
	cfg := (&fakeLoop{}).cfg(&out, 4)
	cfg.Planner, cfg.NoMove = "codex", true
	cfg.plan = func(_ context.Context, planner, _ string) (loopPlan, wire.Usage, error) {
		asked = append(asked, planner)
		return loopPlan{}, wire.Usage{}, errors.New("bad plan")
	}
	if rc := runLoop(context.Background(), cfg, newLoopFile("goal")); rc != 1 || strings.Join(asked, ",") != "codex" {
		t.Fatalf("exit %d, asked %v: want 1 and codex only\n%s", rc, asked, out.String())
	}
}

// An interrupt mid-retry keeps the retry that finished (ok) and leaves the unfinished part for the resume.
func TestLoopInterruptKeepsFinishedRetry(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a", "b"), planDone}, status: func(_ string, retry bool) string {
		if retry {
			return wire.StatusOK
		}
		return wire.StatusStalled
	}}
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cfg := f.cfg(&out, 4)
	inner := cfg.run
	cfg.run = func(c context.Context, round int, ps []loopPart, retry bool, emit func(wire.Envelope)) {
		if !retry {
			inner(c, round, ps, retry, emit)
			return
		}
		inner(c, round, ps[:1], retry, emit) // a finishes its retry, then the interrupt hits b
		cancel()
	}
	st := newLoopFile("goal")
	if rc := runLoop(ctx, cfg, st); rc != 4 {
		t.Fatalf("exit %d, want 4\n%s", rc, out.String())
	}
	saved, _ := loadLoop(st.ID)
	if a := saved.Rounds[0].Parts[0]; a.Status != wire.StatusOK || !a.Retried {
		t.Fatalf("a = %+v, want ok and retried", a)
	}
	g := &fakeLoop{plans: []loopPlan{planDone}}
	if rc := runLoop(context.Background(), g.cfg(&out, 2), saved); rc != 0 || strings.Join(g.runs, ",") != "b" {
		t.Fatalf("resume exit %d, runs %v: want 0 and only b", rc, g.runs)
	}
}

// Same ids with a new prompt is progress; the same ids and prompts after failures stop too.
func TestLoopNoProgressRule(t *testing.T) {
	loopTestEnv(t)
	next := parts("a")
	next.Parts[0].Prompt = "do the next batch"
	f := &fakeLoop{plans: []loopPlan{parts("a"), next, planDone}}
	var out bytes.Buffer
	if rc := runLoop(context.Background(), f.cfg(&out, 4), newLoopFile("goal")); rc != 0 || len(f.runs) != 2 {
		t.Fatalf("new prompt: exit %d, runs %v: want 0 and two runs\n%s", rc, f.runs, out.String())
	}
	g := &fakeLoop{plans: []loopPlan{parts("a"), parts("a"), planDone}, status: func(string, bool) string { return wire.StatusError }}
	if rc := runLoop(context.Background(), g.cfg(&out, 4), newLoopFile("goal")); rc != 1 || len(g.runs) != 2 {
		t.Fatalf("repeat after failure: exit %d, runs %v: want 1 and a, a+retry", rc, g.runs)
	}
}

// done=false with no parts is not success: exit 1, a reason line, and no part run.
func TestLoopEmptyUnfinishedPlanNeedsMain(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{{Done: false, Summary: "not yet"}}}
	var out bytes.Buffer
	st := newLoopFile("goal")
	if rc := runLoop(context.Background(), f.cfg(&out, 4), st); rc != 1 || len(f.runs) != 0 {
		t.Fatalf("exit %d, runs %v: want 1 and none\n%s", rc, f.runs, out.String())
	}
	got, err := loadLoop(st.ID)
	if err != nil || got.Reason != loopEmptyPlan || !strings.Contains(out.String(), loopEmptyPlan) {
		t.Fatalf("reason %q, err %v\n%s", got.Reason, err, out.String())
	}
}

// The planner ask gets this run's deadline; without --timeout it waits out the tools default.
func TestLoopPlannerAskCarriesTimeout(t *testing.T) {
	fs, f := askFlagSet()
	if err := fs.Set("timeout", "45s"); err != nil {
		t.Fatal(err)
	}
	var got []string
	orig := loopAsk
	loopAsk = func(_ context.Context, args []string, out io.Writer) int {
		got = append([]string{}, args...)
		_, _ = out.Write([]byte(`{"status":"ok","structured":{"done":true,"summary":"s","parts":[]}}`))
		return 0
	}
	t.Cleanup(func() { loopAsk = orig })
	if _, _, err := (&askRun{}).takeFlags(fs, f).loopPlanFn()(context.Background(), "claude", "plan"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(got, " "), "--timeout 45s") {
		t.Fatalf("planner args %v lack --timeout 45s", got)
	}
}

// A planner step that crosses the token budget stops before any part launches.
func TestLoopBudgetStopsBeforeParts(t *testing.T) {
	loopTestEnv(t)
	f := &fakeLoop{plans: []loopPlan{parts("a"), planDone}}
	var out bytes.Buffer
	cfg := f.cfg(&out, 4)
	cfg.Budget = 1 // the fake planner reports 1 token
	if rc := runLoop(context.Background(), cfg, newLoopFile("goal")); rc != 4 || len(f.runs) != 0 {
		t.Fatalf("exit %d, runs %v: want 4 and none\n%s", rc, f.runs, out.String())
	}
}

// A failing state write stops the loop with exit 1 before any part is dispatched.
func TestLoopSaveFailureStops(t *testing.T) {
	loopTestEnv(t)
	if err := os.MkdirAll(filepath.Dir(loopDir()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loopDir(), nil, 0o600); err != nil { // a file where the state dir belongs
		t.Fatal(err)
	}
	f := &fakeLoop{plans: []loopPlan{parts("a"), planDone}}
	var out bytes.Buffer
	if rc := runLoop(context.Background(), f.cfg(&out, 4), newLoopFile("goal")); rc != 1 || len(f.runs) != 0 {
		t.Fatalf("exit %d, runs %v: want 1 and none\n%s", rc, f.runs, out.String())
	}
	if !strings.Contains(out.String(), "state not saved at") {
		t.Fatalf("no state-path message:\n%s", out.String())
	}
}

// Inside a dispatch --loop exits 2 before anything runs.
func TestLoopRefusedInsideDispatch(t *testing.T) {
	loopTestEnv(t)
	t.Setenv("HARNESS_DISPATCH_ID", "20261120T000000.000-codex")
	if rc := Dispatch(context.Background(), Request{Args: []string{"--loop", "--dry-run", "x"}}, &bytes.Buffer{}); rc != 2 {
		t.Fatalf("exit %d, want 2", rc)
	}
}

func TestLoopPlannerPromptAndRuneClip(t *testing.T) {
	p := plannerPrompt("ship it", 1, 3, "- R1.a [done]: ok")
	if strings.Contains(p, "<no value>") {
		t.Fatalf("plannerPrompt has an unresolved key: %s", p)
	}
	r := resultOf(loopPart{ID: "a"}, wire.Envelope{Answer: strings.Repeat("é", loopDigestChars+5)})
	if !utf8.ValidString(r.Answer) || utf8.RuneCountInString(r.Answer) > loopDigestChars {
		t.Fatalf("answer not cut on a rune boundary: %d runes", utf8.RuneCountInString(r.Answer))
	}
}

func TestExtraKeysDroppedNotFatal(t *testing.T) {
	raw, notes, err := wire.Structured(`{"done":true,"summary":"s","parts":[],"notes":"x"}`, loopPlanSchema)
	var p loopPlan
	if err != nil || json.Unmarshal(raw, &p) != nil || !p.Done || !slices.Contains(notes, "dropped answer.notes") {
		t.Fatalf("plan=%+v notes=%v err=%v", p, notes, err)
	}
	row := `{"file":"a.go","line":3,"severity":"HIGH","claim":"c","why":"x"}`
	env, err := reviewFindingsFor(reviewEnvelope{Structured: json.RawMessage(`{"findings":[` + row + `],"notes":"x"}`)}, io.Discard, false)
	if err != nil || env.Computed == "unjudged" || !strings.Contains(string(env.Findings), `"claim":"c"`) {
		t.Fatalf("findings=%s computed=%q err=%v", env.Findings, env.Computed, err)
	}
}

func TestParseLoopPlanLenient(t *testing.T) {
	p, _, err := wire.Decode[loopPlan](`{"done":true}`)
	if err != nil || !p.Done {
		t.Fatalf("done only: %v %v", p, err)
	}
	p, notes, err := wire.Decode[loopPlan](`{"done":false,"parts":[{"id":"a","prompt":"p","agent":null}]}`)
	if err != nil || len(p.Parts) != 1 || len(notes) != 1 {
		t.Fatalf("null optional: %v %v %v", p, notes, err)
	}
	if _, _, err = wire.Decode[loopPlan](`{"done":null}`); err == nil {
		t.Fatal("null required must error")
	}
}

// The generated loop-plan schema equals the contract's JSON, key order aside.
func TestLoopPlanSchemaMatchesContract(t *testing.T) {
	want := `{"type":"object","additionalProperties":false,"required":["done"],"properties":{"done":{"type":"boolean"},"summary":{"type":"string"},"parts":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["id","prompt"],"properties":{"id":{"type":"string"},"prompt":{"type":"string"},"agent":{"type":"string"},"model":{"type":"string"},"owns":{"type":"array","items":{"type":"string"}},"timeout":{"type":"string"}}}}}}`
	var a, b any
	if json.Unmarshal([]byte(loopPlanSchema), &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("loop schema differs:\n%s", loopPlanSchema)
	}
}
