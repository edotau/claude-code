package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type stubExec func(context.Context, subagents.LaunchSpec) (subagents.Completion, error)

func (f stubExec) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return f(ctx, spec)
}

func TestDecodeHandback(t *testing.T) {
	got, err := workflow.DecodeHandback("Summary.\n```json\n{\"status\":\"DONE\",\"meta\":{\"k\":\"a\\\"b\"}}\n```")
	if err != nil || got["status"] != "DONE" {
		t.Fatalf("DecodeHandback = %v, %v", got, err)
	}
	for _, bad := range []string{"plain text", `{"ok":true} trailing`, `{"unterminated":`} {
		if _, err := workflow.DecodeHandback(bad); err == nil {
			t.Fatalf("DecodeHandback accepted %q", bad)
		}
	}
}

func TestEngineBuiltinsGatesAndValidation(t *testing.T) {
	nop := stubExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
		return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK}, nil
	})
	doc := &skilldoc.Doc{
		Name: "demo",
		Front: skilldoc.Frontmatter{Inputs: map[string]skilldoc.InputSpec{
			"name": {Required: true, Default: "world"},
			"skip": {Default: false},
		}},
		Stages: []skilldoc.Stage{
			{Key: "prep", Kind: skilldoc.StageBuiltin, Use: "greet"},
			{Key: "optional", Kind: skilldoc.StageBuiltin, Use: "greet", When: "inputs.skip == true"},
			{Key: "approve", Kind: skilldoc.StageGate, Needs: []string{"prep"}},
		},
	}
	eng := &workflow.Engine{
		Builtins: map[string]workflow.Handler{
			"greet": func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				return map[string]any{"msg": "hi " + vars["name"].(string)}, nil
			},
		},
		Gate: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return nil, workflow.ErrWaiting
		},
	}
	report, err := eng.Run(t.Context(), doc, workflow.Vars{}, nop)
	if err != nil || report.Status != status.WorkBlocked || report.Stages[0].Status != status.WorkPassed || report.Stages[1].Status != status.WorkSkipped {
		t.Fatalf("Engine.Run = %+v, %v", report, err)
	}
	cycle := &skilldoc.Doc{Name: "cyc", Stages: []skilldoc.Stage{
		{Key: "a", Kind: skilldoc.StageBuiltin, Use: "x", Needs: []string{"b"}},
		{Key: "b", Kind: skilldoc.StageBuiltin, Use: "x", Needs: []string{"a"}},
	}}
	if _, err := eng.Run(t.Context(), cycle, nil, nop); err == nil {
		t.Fatal("Engine.Run accepted stage cycle")
	}
}

func TestEngineAgentAndFanOut(t *testing.T) {
	base := subagents.LaunchSpec{
		Workdir: t.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
			Login: route.ProviderAnthropic.Login("test"), Model: "test-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	exec := stubExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
		return subagents.Completion{
			Trace:  spec.Trace,
			Status: status.DispatchOK,
			Answer: `{"status":"DONE","summary":"ok","unfixed":[]}`,
		}, nil
	})
	doc := &skilldoc.Doc{
		Name: "fan",
		Stages: []skilldoc.Stage{
			{Key: "solo", Kind: skilldoc.StageAgent, ReadOnly: true, Prose: "check"},
			{Key: "many", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items", Needs: []string{"solo"}, Prose: "check item"},
		},
	}
	eng := &workflow.Engine{Base: base, Concurrency: 2}
	items := []workflow.Slice{{Key: "first"}, {Key: "second"}}
	report, err := eng.Run(t.Context(), doc, workflow.Vars{"items": items}, exec)
	if err != nil || report.Status != status.WorkPassed || len(report.Stages[1].Workers) != 2 {
		t.Fatalf("Engine.Run fan-out = %+v, %v", report, err)
	}
}

func TestRunLoopConvergenceUntilAndNoProgress(t *testing.T) {
	// 1. Stops via until expression on iteration 2 when review.converged flips true.
	doc, handlers := workflow.Sequential("rev", workflow.Step{
		Key: "review",
		Handler: func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
			iter := vars["iteration"].(int)
			return map[string]any{"patch_id": "p" + string(rune('0'+iter)), "open_count": 2 - iter, "converged": iter >= 2}, nil
		},
	})
	doc.Front.Loop = skilldoc.Loop{MaxIter: 5, Until: []string{"review.converged == true"}, Unchanged: "review.patch_id"}
	rep, err := (&workflow.Engine{Builtins: handlers}).Run(t.Context(), doc, nil, nil)
	if err != nil || rep.Loop == nil || rep.Loop.Iterations != 2 || rep.Loop.Exit != status.LoopUntil {
		t.Fatalf("doc loop converged = %+v, %v", rep, err)
	}
	// 2. Stops early via until expression on open_count.
	doc2, h2 := workflow.Sequential("rev-until", workflow.Step{
		Key: "review",
		Handler: func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
			iter := vars["iteration"].(int)
			return map[string]any{"patch_id": "q" + string(rune('0'+iter)), "open_count": 3 - iter}, nil
		},
	})
	doc2.Front.Loop = skilldoc.Loop{MaxIter: 5, Until: []string{"review.open_count == 0"}}
	rep2, err := (&workflow.Engine{Builtins: h2}).Run(t.Context(), doc2, nil, nil)
	if err != nil || rep2.Loop == nil || rep2.Loop.Iterations != 3 || rep2.Loop.Exit != status.LoopUntil {
		t.Fatalf("doc loop until = %+v, %v", rep2, err)
	}
	// 3. Stops early on unchanged when patch_id repeats across rounds.
	doc3, h3 := workflow.Sequential("rev-stall", workflow.Step{
		Key: "review",
		Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"patch_id": "same", "open_count": 2, "converged": false}, nil
		},
	})
	doc3.Front.Loop = skilldoc.Loop{MaxIter: 5, Unchanged: "review.patch_id"}
	rep3, err := (&workflow.Engine{Builtins: h3}).Run(t.Context(), doc3, nil, nil)
	if err != nil || rep3.Loop == nil || rep3.Loop.Iterations != 2 || rep3.Loop.Exit != status.LoopUnchanged {
		t.Fatalf("doc loop stall = %+v, %v", rep3, err)
	}
	verifyLoopStreamAndWorkingMemory(t)
	verifyHandlersToolsAndSubWorkflowDepth(t)
}

type stubWorkingStore struct {
	mu      sync.Mutex
	entries map[string][]memo.Entry
}

func (s *stubWorkingStore) NotesFor(context.Context, []graph.NodeID) ([]memo.IndexRow, error) {
	return nil, nil
}
func (s *stubWorkingStore) CheckStale(context.Context, graph.Resolver, string) ([]memo.StaleLink, error) {
	return nil, nil
}
func (s *stubWorkingStore) Remember(_ context.Context, sid string, e memo.Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = map[string][]memo.Entry{}
	}
	s.entries[sid] = append(s.entries[sid], e)
	return nil
}
func (s *stubWorkingStore) ClearSession(_ context.Context, sid string) error {
	s.mu.Lock()
	delete(s.entries, sid)
	s.mu.Unlock()
	return nil
}
func (s *stubWorkingStore) Recall(_ context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var hits []memo.RecallHit
	for _, e := range s.entries[req.SessionID] {
		hits = append(hits, memo.RecallHit{Name: e.Title, Snippet: e.Body, Score: 1})
	}
	return memo.RecallResult{Hits: hits}, nil
}

func verifyLoopStreamAndWorkingMemory(t *testing.T) {
	t.Helper()
	ws := &stubWorkingStore{}
	var seenRound2Memory bool
	doc, h := workflow.Sequential("stream-mem", workflow.Step{
		Key: "step1", AutoMemory: true,
		Handler: func(ctx context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
			iter := vars["iteration"].(int)
			if iter == 2 {
				res, _ := workflow.MemoryFromContext(ctx).Recall(ctx, memo.RecallRequest{SessionID: workflow.SessionFromContext(ctx)})
				seenRound2Memory = len(res.Hits) > 0
			}
			return map[string]any{"note": "round-finding", "converged": iter >= 2}, nil
		},
	})
	doc.Front.Loop = skilldoc.Loop{MaxIter: 3, Until: []string{"step1.converged == true"}}
	eng := &workflow.Engine{Builtins: h, Memory: ws, AutoMemory: true}
	stream := eng.RunStream(t.Context(), doc, nil, nil, workflow.WithTextOnly(), workflow.WithBufferSize(4))
	var sawDone, sawIter bool
	for ev := range stream.Chunks() {
		if ev.Kind == workflow.EventIterationStart {
			sawIter = true
		}
		if ev.Kind == workflow.EventWorkflowDone {
			sawDone = true
		}
		if ev.Output != nil {
			t.Fatalf("WithTextOnly leaked Output payload: %+v", ev)
		}
	}
	rep, err := stream.Wait()
	if err != nil || rep.Loop == nil || rep.Loop.Exit != status.LoopUntil || !sawDone || !sawIter || !seenRound2Memory {
		t.Fatalf("doc loop RunStream = (%+v, %v) done=%v iter=%v mem=%v", rep, err, sawDone, sawIter, seenRound2Memory)
	}
}

type stubInvoker func(context.Context, string, map[string]any) (map[string]any, error)

func (f stubInvoker) CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	return f(ctx, name, args)
}

func verifyHandlersToolsAndSubWorkflowDepth(t *testing.T) {
	t.Helper()
	reg := workflow.NewRegistry()
	chain := workflow.ChainHandlers(
		func(_ context.Context, in string, _ *capability.HandlerCapabilities) (string, error) {
			return in + "-a", nil
		},
		workflow.ParallelHandlers(
			func(_ context.Context, in string, _ *capability.HandlerCapabilities) (string, error) {
				return in + "-1", nil
			},
			func(_ context.Context, in string, _ *capability.HandlerCapabilities) (string, error) {
				return in + "-2", nil
			},
		),
	)
	workflow.RegisterHandler(reg, "combo", "chained+parallel", chain)
	var fatalCalls int
	inv := stubInvoker(func(_ context.Context, name string, _ map[string]any) (map[string]any, error) {
		if name == "bad.tool" {
			fatalCalls++
			return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: name, Message: "bad"}
		}
		return map[string]any{"ok": name}, nil
	})
	doc, _ := workflow.Sequential("h-test",
		workflow.Step{Key: "one", Use: "combo"},
		workflow.Step{Key: "two", Use: "ext.tool"},
	)
	eng := &workflow.Engine{Builtins: reg.Handlers(), Tools: inv}
	rep, err := eng.Run(t.Context(), doc, workflow.Vars{"input": "go"}, nil)
	if err != nil || rep.Status != status.WorkPassed || !strings.Contains(rep.Outputs["one"].(map[string]any)["output"].(string), "go-a-1") {
		t.Fatalf("handler+tools run = (%+v, %v)", rep, err)
	}
	failDoc := &skilldoc.Doc{Name: "fatal", Stages: []skilldoc.Stage{
		{Key: "f", Kind: skilldoc.StageBuiltin, Use: "bad.tool", OnFail: skilldoc.OnFail{Retry: 3}},
	}}
	if _, err := eng.Run(t.Context(), failDoc, nil, nil); err == nil || fatalCalls != 1 {
		t.Fatalf("fatal tool retried %d times (want 1), err=%v", fatalCalls, err)
	}
	verifySubWorkflowDepth(t)
}

func verifySubWorkflowDepth(t *testing.T) {
	t.Helper()
	eng := &workflow.Engine{
		MaxDepth: 2,
		Load: func(_ context.Context, name string) (*skilldoc.Doc, error) {
			return &skilldoc.Doc{
				Name:   name,
				Stages: []skilldoc.Stage{{Key: "next", Include: name + "-child"}},
			}, nil
		},
	}
	root := &skilldoc.Doc{Name: "root", Stages: []skilldoc.Stage{{Key: "sub", Include: "child-1"}}}
	_, err := eng.Run(t.Context(), root, nil, nil)
	var subErr *workflow.SubWorkflowError
	if !errors.As(err, &subErr) || subErr.Depth != 3 || len(subErr.Path) != 3 {
		t.Fatalf("expected SubWorkflowError depth=3, got %v (%+v)", err, subErr)
	}
	verifyReadyQueueEarlyExitAndStreamRollup(t)
}

type stubStreamStepExec struct {
	msgs []subagents.StreamMsg
	comp subagents.Completion
}

func (s stubStreamStepExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	c := s.comp
	c.Trace = spec.Trace
	return c, nil
}

func (s stubStreamStepExec) RunStepStream(
	_ context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	for _, m := range s.msgs {
		if onMsg != nil {
			onMsg(m)
		}
	}
	c := s.comp
	c.Trace = spec.Trace
	return c, nil
}

func verifyReadyQueueEarlyExitAndStreamRollup(t *testing.T) {
	t.Helper()
	slowStarted, releaseSlow := make(chan struct{}), make(chan struct{})
	doc, h := workflow.DAG("ready-dag",
		workflow.Step{Key: "slow", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			close(slowStarted)
			<-releaseSlow
			return map[string]any{"ok": true}, nil
		}},
		workflow.Step{Key: "fast", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"ok": true}, nil
		}},
		workflow.Step{Key: "after-fast", Needs: []string{"fast"}, Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-slowStarted
			close(releaseSlow)
			return map[string]any{"ok": true}, nil
		}},
	)
	rep, err := (&workflow.Engine{Builtins: h, Concurrency: 2}).Run(t.Context(), doc, nil, nil)
	if err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("ready-queue Engine.Run = (%+v, %v)", rep, err)
	}
	earlyDoc, eh := workflow.Sequential("early",
		workflow.Step{Key: "s1", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"done": true}, workflow.ErrEarlyExit
		}},
		workflow.Step{Key: "s2", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return nil, errors.New("should not run after ErrEarlyExit")
		}},
	)
	earlyRep, err := (&workflow.Engine{Builtins: eh}).Run(t.Context(), earlyDoc, nil, nil)
	if err != nil || earlyRep.Status != status.WorkPassed || earlyRep.Stages[1].Status != status.WorkSkipped {
		t.Fatalf("ErrEarlyExit = (%+v, %v)", earlyRep, err)
	}
	verifyStreamRollupAndStageTimeout(t)
}

func verifyStreamRollupAndStageTimeout(t *testing.T) {
	t.Helper()
	base := subagents.LaunchSpec{
		Workdir: t.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
			Login: route.ProviderAnthropic.Login("test"), Model: "test-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	exec := stubStreamStepExec{
		msgs: []subagents.StreamMsg{
			{Kind: subagents.StreamText, Text: "hel"},
			{Kind: subagents.StreamText, Text: "lo"},
			{Kind: subagents.StreamToolUse, ToolName: "web.search"},
		},
		comp: subagents.Completion{
			Status: status.DispatchOK,
			Answer: `{"status":"DONE","summary":"ok","unfixed":[]}`,
			Usage:  meter.Usage{InputTokens: 10, OutputTokens: 5, Requests: 1},
			Spend:  meter.Spend{USDMicros: 42},
		},
	}
	doc, _ := workflow.Sequential("stream-rollup", workflow.AgentStep("a", "say hi"))
	stream := (&workflow.Engine{Base: base}).RunStream(t.Context(), doc, nil, exec, workflow.WithFlushInterval(time.Hour))
	var deltas, tools int
	for ev := range stream.Chunks() {
		if ev.Kind == workflow.EventStageDelta && ev.Delta == "hello" {
			deltas++
		}
		if ev.Kind == workflow.EventToolCall && ev.ToolName == "web.search" {
			tools++
		}
	}
	rep, err := stream.Wait()
	if err != nil || rep.Usage.TotalTokens() != 15 || rep.Spend.USDMicros != 42 || deltas != 1 || tools != 1 {
		t.Fatalf("stream rollup = (%+v, %v) deltas=%d tools=%d", rep, err, deltas, tools)
	}
	hangDoc, hh := workflow.Sequential("timeout", workflow.Step{
		Key: "hang", Timeout: time.Millisecond,
		Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	if _, err := (&workflow.Engine{Builtins: hh}).Run(t.Context(), hangDoc, nil, nil); err == nil {
		t.Fatal("StageTimeout did not cancel hanging stage")
	}
	verifyFailFastForksAndWaitDrain(t)
}

func verifyFailFastForksAndWaitDrain(t *testing.T) {
	t.Helper()
	var nilCaps *capability.HandlerCapabilities
	if ws, ok := nilCaps.WorkingMemory(); ok || ws != nil {
		t.Fatalf("nil HandlerCapabilities.WorkingMemory() = (%v, %v)", ws, ok)
	}
	started, siblingCanceled := make(chan struct{}), make(chan struct{})
	doc, h := workflow.Parallel("ff", workflow.ParallelFailFast,
		workflow.Step{Key: "slow", Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			close(started)
			<-ctx.Done()
			close(siblingCanceled)
			return nil, ctx.Err()
		}},
		workflow.Step{Key: "boom", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-started
			return nil, errors.New("fatal branch error")
		}},
	)
	eng := &workflow.Engine{Builtins: h, Concurrency: 2, ParallelPolicy: workflow.ParallelFailFast}
	_, err := eng.Run(t.Context(), doc, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "fatal branch error") || strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("ParallelFailFast err = %v, want only root failure without sibling cancel noise", err)
	}
	<-siblingCanceled
	// Wait() without draining Chunks() on a tiny buffer=1 must never deadlock.
	sDoc, sh := workflow.Sequential("drain",
		workflow.Step{Key: "s1", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"a": 1}, nil
		}},
		workflow.Step{Key: "s2", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"b": 2}, nil
		}},
	)
	rep, err := (&workflow.Engine{Builtins: sh}).RunStream(t.Context(), sDoc, nil, nil, workflow.WithBufferSize(1)).Wait()
	if err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("undrained RunStream.Wait = (%+v, %v)", rep, err)
	}
	verifyFanOutSessionForking(t)
}

func verifyFanOutSessionForking(t *testing.T) {
	t.Helper()
	wm := bank.NewWorkingMemory(nil, "")
	fanDoc := &skilldoc.Doc{
		Name: "fan-mem",
		Stages: []skilldoc.Stage{{
			Key: "fan", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items",
			Steps: []skilldoc.Stage{{Key: "w", Kind: skilldoc.StageBuiltin, Use: "work", AutoMemory: true}},
		}},
	}
	eng := &workflow.Engine{
		Base:       subagents.LaunchSpec{Workdir: t.TempDir()},
		Memory:     wm,
		AutoMemory: true,
		Builtins: map[string]workflow.Handler{
			"work": func(ctx context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				item := vars["item"].(workflow.Slice)
				marker := "alpha"
				if item.Key == "bad" {
					marker = "beta"
				}
				_ = workflow.WorkingMemoryFromContext(ctx).Remember(ctx, workflow.SessionFromContext(ctx),
					memo.Entry{Title: item.Key, Body: marker + "token"})
				if item.Key == "bad" {
					return nil, errors.New("branch failed")
				}
				return map[string]any{"ok": item.Key}, nil
			},
		},
	}
	ctx := workflow.WithSession(t.Context(), "parent-fan")
	_, _ = eng.Run(ctx, fanDoc, workflow.Vars{"items": []workflow.Slice{{Key: "good"}, {Key: "bad"}}}, nil)
	goodHits, _ := wm.Recall(ctx, memo.RecallRequest{Query: "alphatoken", SessionID: "parent-fan"})
	badHits, _ := wm.Recall(ctx, memo.RecallRequest{Query: "betatoken", SessionID: "parent-fan"})
	if len(goodHits.Hits) == 0 || len(badHits.Hits) != 0 {
		t.Fatalf("fan-out COW commit/discard mismatch: good=%d bad=%d", len(goodHits.Hits), len(badHits.Hits))
	}
}

func TestFanOutFailFastSkipsQueuedSlices(t *testing.T) {
	var ran atomic.Int32
	items := make([]workflow.Slice, 12)
	for i := range items {
		items[i] = workflow.Slice{Key: fmt.Sprintf("s%02d", i)}
	}
	doc := &skilldoc.Doc{
		Name: "fan-ff",
		Stages: []skilldoc.Stage{{
			Key: "fan", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items",
			Steps: []skilldoc.Stage{{Key: "w", Kind: skilldoc.StageBuiltin, Use: "work"}},
		}},
	}
	eng := &workflow.Engine{
		Base:           subagents.LaunchSpec{Workdir: t.TempDir()},
		Concurrency:    2,
		ParallelPolicy: workflow.ParallelFailFast,
		Builtins: map[string]workflow.Handler{
			"work": func(ctx context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				ran.Add(1)
				item := vars["item"].(workflow.Slice)
				if item.Key == "s00" {
					return nil, errors.New("root slice boom")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	}
	_, err := eng.Run(t.Context(), doc, workflow.Vars{"items": items}, nil)
	if err == nil || !strings.Contains(err.Error(), "root slice boom") || strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("fan-out fail-fast err = %v", err)
	}
	if got := ran.Load(); got >= int32(len(items)) {
		t.Fatalf("fail-fast ran all %d slices, want queued slices skipped", got)
	}
	verifyParallelCanceledFanOut(t)
}

func verifyParallelCanceledFanOut(t *testing.T) {
	t.Helper()
	// A sibling fan_out canceled under ParallelFailFast must not leak context.Canceled into top-level err.
	fanStarted := make(chan struct{})
	parDoc := &skilldoc.Doc{
		Name: "par-fan-ff",
		Stages: []skilldoc.Stage{
			{
				Key: "fan", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items",
				Steps: []skilldoc.Stage{{Key: "w", Kind: skilldoc.StageBuiltin, Use: "hang"}},
			},
			{Key: "boom", Kind: skilldoc.StageBuiltin, Use: "boom"},
		},
	}
	parEng := &workflow.Engine{
		Base: subagents.LaunchSpec{Workdir: t.TempDir()}, Concurrency: 2, ParallelPolicy: workflow.ParallelFailFast,
		Builtins: map[string]workflow.Handler{
			"hang": func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
				select {
				case <-fanStarted:
				default:
					close(fanStarted)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
			"boom": func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
				<-fanStarted
				return nil, errors.New("sibling boom")
			},
		},
	}
	_, parErr := parEng.Run(t.Context(), parDoc, workflow.Vars{"items": []workflow.Slice{{Key: "a"}}}, nil)
	if parErr == nil || !strings.Contains(parErr.Error(), "sibling boom") || strings.Contains(parErr.Error(), "context canceled") {
		t.Fatalf("parallel canceled fan_out err = %v, want only sibling boom", parErr)
	}
}

type nonBlockingDeltaExec struct {
	deltasDone chan struct{}
	count      int
}

func (e nonBlockingDeltaExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func (e nonBlockingDeltaExec) RunStepStream(
	_ context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	for i := range e.count {
		onMsg(subagents.StreamMsg{Kind: subagents.StreamText, Text: fmt.Sprintf("%d,", i)})
	}
	close(e.deltasDone)
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func TestStreamDeltaCoalescesNonBlockingUnderBackpressure(t *testing.T) {
	base := subagents.LaunchSpec{
		Workdir: t.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
			Login: route.ProviderAnthropic.Login("test"), Model: "test-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	exec := nonBlockingDeltaExec{deltasDone: make(chan struct{}), count: 100}
	doc, _ := workflow.Sequential("bp", workflow.AgentStep("a", "burst"))
	stream := (&workflow.Engine{Base: base}).RunStream(t.Context(), doc, nil, exec, workflow.WithBufferSize(1))
	// Producer must finish all 100 deltas before consumer reads a single event from Chunks().
	<-exec.deltasDone
	var combined strings.Builder
	var sawDone bool
	for ev := range stream.Chunks() {
		if ev.Kind == workflow.EventStageDelta {
			combined.WriteString(ev.Delta)
		}
		if ev.Kind == workflow.EventWorkflowDone {
			sawDone = true
		}
	}
	var want strings.Builder
	for i := range exec.count {
		fmt.Fprintf(&want, "%d,", i)
	}
	if rep, err := stream.Wait(); err != nil || rep.Status != status.WorkPassed || !sawDone || combined.String() != want.String() {
		t.Fatalf("backpressure stream = (%+v, %v) done=%v textMatch=%v", rep, err, sawDone, combined.String() == want.String())
	}
}

func TestRunStreamParentCancelUnblocksFullBuffer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	doc, h := workflow.Sequential("full-cancel",
		workflow.Step{Key: "s1", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return map[string]any{"ok": true}, nil
		}},
		workflow.Step{Key: "s2", Handler: func(sctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-sctx.Done()
			return nil, sctx.Err()
		}},
	)
	stream := (&workflow.Engine{Builtins: h}).RunStream(ctx, doc, nil, nil, workflow.WithBufferSize(1))
	// Cancel parent ctx without reading Chunks() or calling stream.Cancel(); Wait() must return promptly.
	cancel()
	if _, err := stream.Wait(); err == nil {
		t.Fatal("canceled RunStream returned nil error")
	}
}
