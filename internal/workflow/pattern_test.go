package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/workflow"
)

type boxInput struct {
	Tags   []string          `json:"tags"`
	Values map[string]string `json:"values"`
	Round  int               `json:"round"`
}

type boxOutput struct {
	Items []string `json:"items"`
	Round int      `json:"round"`
}

func okCompletion(t *testing.T, v any, done bool) subagents.Completion {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	return subagents.Completion{
		Status:     status.DispatchOK,
		Structured: raw,
		Handback:   &subagents.Handback{Status: status.HandbackDone, Summary: "ok", Unfixed: []string{}, Done: done},
	}
}

func testRunner(t *testing.T, slots int, launch workflow.LaunchFunc, owns workflow.OwnsFunc, hooks workflow.Hooks) *workflow.Runner {
	t.Helper()
	if owns == nil {
		owns = func([]subagents.Brief) error { return nil }
	}
	r, err := workflow.New(workflow.Config{
		Slots:     slots,
		SlotWait:  2 * time.Second,
		Hooks:     hooks,
		Launch:    launch,
		Lease:     func(context.Context, string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(context.Context, string, string) (string, error) { return "", nil },
		CheckOwns: owns,
	})
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	return r
}

func leafSpec(goal string, owns ...string) subagents.Brief {
	return subagents.Brief{
		Schema:    subagents.BriefSchema,
		Goal:      goal,
		Route:     route.Overlay{Agent: route.AgentClaude},
		Owns:      owns,
		ReadOnly:  len(owns) == 0,
		DoneCheck: "ok",
	}
}

func mergeBox(a, b boxOutput) (boxOutput, error) {
	return boxOutput{Items: append(slices.Clone(a.Items), b.Items...)}, nil
}

// Defect 1: parallel agents must never share mutable input state.
func TestFanOutIsolatedInputCopies(t *testing.T) {
	var seen sync.Map
	r := testRunner(t, 4, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		var in boxInput
		if err := json.Unmarshal(b.Input, &in); err != nil {
			return subagents.Completion{}, err
		}
		if len(in.Tags) != 1 || in.Tags[0] != "orig" || in.Values["k"] != "v" {
			return subagents.Completion{}, fmt.Errorf("mutated input seen by %s: %+v", b.Goal, in)
		}
		in.Tags[0] = "dirty-" + b.Goal
		in.Values["k"] = b.Goal
		seen.Store(b.Goal, true)
		return okCompletion(t, boxOutput{Items: []string{b.Goal}}, true), nil
	}, nil, workflow.Hooks{})

	s0 := workflow.Leaf[boxInput, boxOutput](r, leafSpec("a"))
	s1 := workflow.Leaf[boxInput, boxOutput](r, leafSpec("b"))
	s2 := workflow.Leaf[boxInput, boxOutput](r, leafSpec("c"))
	fan, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox}, s0, s1, s2)
	if err != nil {
		t.Fatalf("FanOut: %v", err)
	}
	orig := boxInput{Tags: []string{"orig"}, Values: map[string]string{"k": "v"}}
	res, err := fan.Run(context.Background(), workflow.Brief[boxInput]{Input: orig})
	if err != nil || res.Status != status.ResultOK {
		t.Fatalf("Run: status=%s err=%v", res.Status, err)
	}
	if orig.Tags[0] != "orig" || orig.Values["k"] != "v" {
		t.Fatalf("caller input mutated: %+v", orig)
	}
}

// Defect 2: concurrency is bounded by the single process limiter, and nested fan-out never deadlocks.
func TestNestedFanOutBoundedSlotsNoDeadlock(t *testing.T) {
	const limit = 2
	var active, peak atomic.Int32
	r := testRunner(t, limit, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		active.Add(-1)
		return okCompletion(t, boxOutput{Items: []string{b.Goal}}, true), nil
	}, nil, workflow.Hooks{})

	inner1, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox},
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("1a")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("1b")),
	)
	if err != nil {
		t.Fatalf("inner1: %v", err)
	}
	inner2, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox},
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("2a")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("2b")),
	)
	if err != nil {
		t.Fatalf("inner2: %v", err)
	}
	outer, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox}, inner1, inner2)
	if err != nil {
		t.Fatalf("outer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := outer.Run(ctx, workflow.Brief[boxInput]{})
	if err != nil || res.Status != status.ResultOK {
		t.Fatalf("outer.Run: status=%s err=%v", res.Status, err)
	}
	if peak.Load() > limit {
		t.Fatalf("peak concurrency = %d, exceeds slot limit %d", peak.Load(), limit)
	}
	want := []string{"1a", "1b", "2a", "2b"}
	if !slices.Equal(res.Output.Items, want) {
		t.Fatalf("items = %v, want %v", res.Output.Items, want)
	}
}

// Defect 3: fan-out merges in plan order regardless of completion arrival order.
func TestFanOutDeterministicMergeOrder(t *testing.T) {
	delays := map[string]time.Duration{"first": 60 * time.Millisecond, "second": 30 * time.Millisecond, "third": 0}
	r := testRunner(t, 4, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		time.Sleep(delays[b.Goal])
		return okCompletion(t, boxOutput{Items: []string{b.Goal}}, true), nil
	}, nil, workflow.Hooks{})

	fan, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox},
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("first")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("second")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("third")),
	)
	if err != nil {
		t.Fatalf("FanOut: %v", err)
	}
	res, err := fan.Run(context.Background(), workflow.Brief[boxInput]{})
	if err != nil || res.Status != status.ResultOK {
		t.Fatalf("Run: status=%s err=%v", res.Status, err)
	}
	want := []string{"first", "second", "third"}
	if !slices.Equal(res.Output.Items, want) {
		t.Fatalf("merged order = %v, want plan order %v", res.Output.Items, want)
	}
}

// Defect 4: sibling failures are never dropped; CollectAll reports partial with every error, FailFast cancels siblings.
func TestFanOutPreservesAllFailuresAndFailFastCancels(t *testing.T) {
	var canceled atomic.Bool
	r := testRunner(t, 4, func(ctx context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		switch b.Goal {
		case "fail":
			return subagents.Completion{}, errors.New("boom")
		case "slow":
			select {
			case <-ctx.Done():
				canceled.Store(true)
				return subagents.Completion{}, ctx.Err()
			case <-time.After(2 * time.Second):
				return okCompletion(t, boxOutput{Items: []string{"slow"}}, true), nil
			}
		default:
			return okCompletion(t, boxOutput{Items: []string{"ok"}}, true), nil
		}
	}, nil, workflow.Hooks{})

	collectFan, err := workflow.FanOut(r, workflow.Options[boxOutput]{Policy: workflow.CollectAll, Merge: mergeBox},
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("ok")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("fail")),
	)
	if err != nil {
		t.Fatalf("CollectAll FanOut: %v", err)
	}
	res, err := collectFan.Run(context.Background(), workflow.Brief[boxInput]{})
	if err != nil {
		t.Fatalf("CollectAll Run err: %v", err)
	}
	if res.Status != status.ResultPartial || res.Err == nil || len(res.Leaves) != 2 || res.Leaves[1].Err == nil {
		t.Fatalf("CollectAll dropped failure: status=%s err=%v leaves=%+v", res.Status, res.Err, res.Leaves)
	}

	fastFan, err := workflow.FanOut(r, workflow.Options[boxOutput]{Policy: workflow.FailFast, Merge: mergeBox},
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("fail")),
		workflow.Leaf[boxInput, boxOutput](r, leafSpec("slow")),
	)
	if err != nil {
		t.Fatalf("FailFast FanOut: %v", err)
	}
	_, _ = fastFan.Run(context.Background(), workflow.Brief[boxInput]{})
	if !canceled.Load() {
		t.Fatal("FailFast did not cancel slow sibling")
	}
}

// Defect 5a: leaf contexts are canceled before the next loop round (not leaked until Loop returns).
func TestLoopCancelsEachLeafContextBeforeNext(t *testing.T) {
	var prevCtx context.Context
	var leaked atomic.Bool
	r := testRunner(t, 2, func(ctx context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		var in boxOutput
		_ = json.Unmarshal(b.Input, &in)
		if prevCtx != nil && prevCtx.Err() == nil {
			leaked.Store(true)
		}
		prevCtx = ctx
		next := in.Round + 1
		return okCompletion(t, boxOutput{Round: next}, next >= 3), nil
	}, nil, workflow.Hooks{})

	lp := workflow.Loop(workflow.Leaf[boxOutput, boxOutput](r, leafSpec("iter")), 5)
	res, err := lp.Run(context.Background(), workflow.Brief[boxOutput]{Input: boxOutput{Round: 0}})
	if err != nil || !res.Done || res.Output.Round != 3 {
		t.Fatalf("Loop: done=%v round=%d err=%v", res.Done, res.Output.Round, err)
	}
	if leaked.Load() {
		t.Fatal("previous round context was still live when next round started")
	}
}

// Defect 5b: Stop cancels running leaves, discards their worktrees, and reports their dispatch ids.
func TestRunnerStopCancelsRunningLeaves(t *testing.T) {
	started := make(chan struct{})
	var released atomic.Bool
	stopRunner, err := workflow.New(workflow.Config{
		Slots: 2,
		Lease: func(context.Context, string) (string, func(), error) {
			return "/tmp/fake-wt", func() { released.Store(true) }, nil
		},
		Diff:      func(context.Context, string, string) (string, error) { return "", nil },
		CheckOwns: func([]subagents.Brief) error { return nil },
		Launch: func(ctx context.Context, _ subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			close(started)
			<-ctx.Done()
			return subagents.Completion{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatalf("New stopRunner: %v", err)
	}
	spec := leafSpec("hang", "a.go")
	spec.Base = "deadbeef"
	step := workflow.Leaf[boxInput, boxOutput](stopRunner, spec)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = step.Run(context.Background(), workflow.Brief[boxInput]{})
	}()
	<-started
	stoppedIDs := stopRunner.Stop()
	<-doneCh
	if len(stoppedIDs) != 1 || !released.Load() {
		t.Fatalf("Stop ids=%v released=%v, want 1 id and released worktree", stoppedIDs, released.Load())
	}
}

// Defect 6: unknown branch key and overlapping owns fail at build time before any leaf launches.
func TestBranchUnknownKeyAndFanOutOverlapBuildErrors(t *testing.T) {
	type kind string
	const (
		kA kind = "a"
		kB kind = "b"
	)
	var launched atomic.Int32
	r := testRunner(t, 2, func(context.Context, subagents.Brief, string, []byte) (subagents.Completion, error) {
		launched.Add(1)
		return okCompletion(t, boxOutput{}, true), nil
	}, func([]subagents.Brief) error {
		return errors.New("overlap on pkg/")
	}, workflow.Hooks{})

	stepA := workflow.Leaf[boxInput, boxOutput](r, leafSpec("a", "pkg/"))
	stepB := workflow.Leaf[boxInput, boxOutput](r, leafSpec("b", "pkg/"))
	if _, err := workflow.Branch(func(boxInput) kind { return kA }, []kind{kA, kB}, map[kind]workflow.Step[boxInput, boxOutput]{kA: stepA}); err == nil {
		t.Fatal("Branch with missing key kB should fail at construction")
	}
	if _, err := workflow.FanOut(r, workflow.Options[boxOutput]{Merge: mergeBox}, stepA, stepB); err == nil {
		t.Fatal("FanOut with overlapping owns should fail at construction")
	}
	if launched.Load() != 0 {
		t.Fatalf("launched=%d, want 0", launched.Load())
	}
}

// Defect 7: Loop terminates on typed Result.Done (not magic keys), and After/Error hooks always run after Before.
func TestLoopTypedDoneBoundAndHooksInvariant(t *testing.T) {
	var before, after, errHook atomic.Int32
	var seenIDs []ids.DispatchID
	var mu sync.Mutex
	hooks := workflow.Hooks{
		Before: func(_ context.Context, id ids.DispatchID, _ subagents.Brief) {
			before.Add(1)
			mu.Lock()
			seenIDs = append(seenIDs, id)
			mu.Unlock()
		},
		After: func(context.Context, ids.DispatchID, subagents.LeafOutcome) { after.Add(1) },
		Error: func(context.Context, ids.DispatchID, subagents.DispatchError) { errHook.Add(1) },
	}
	r := testRunner(t, 2, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		var in boxOutput
		_ = json.Unmarshal(b.Input, &in)
		if b.Goal == "fail-once" {
			return subagents.Completion{}, errors.New("leaf failed")
		}
		return okCompletion(t, boxOutput{Round: in.Round + 1}, false), nil
	}, nil, hooks)

	// Loop hits bound=2 without Done -> stops at 2 with Done==false.
	lp := workflow.Loop(workflow.Leaf[boxOutput, boxOutput](r, leafSpec("never-done")), 2)
	res, err := lp.Run(context.Background(), workflow.Brief[boxOutput]{})
	if err != nil || res.Done || res.Output.Round != 2 || len(res.Leaves) != 2 {
		t.Fatalf("bound loop: done=%v round=%d leaves=%d err=%v", res.Done, res.Output.Round, len(res.Leaves), err)
	}
	// Failed leaf still fires Error and After hooks.
	failStep := workflow.Leaf[boxOutput, boxOutput](r, leafSpec("fail-once"))
	fres, _ := failStep.Run(context.Background(), workflow.Brief[boxOutput]{})
	if fres.Status != status.ResultFailed {
		t.Fatalf("expected failed leaf, got %s", fres.Status)
	}
	if before.Load() != 3 || after.Load() != 3 || errHook.Load() != 1 {
		t.Fatalf("hooks before=%d after=%d error=%d, want 3/3/1", before.Load(), after.Load(), errHook.Load())
	}
	if seenIDs[0] == seenIDs[1] {
		t.Fatalf("loop rounds reused dispatch id %s", seenIDs[0])
	}
}
