package workflow_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type subIn struct {
	Topic string `json:"topic"`
}

type subOut struct {
	Summary string `json:"summary"`
}

func TestAsStepComposesDeclarativeWorkflowIntoPatternChain(t *testing.T) {
	doc, handlers := workflow.Sequential("summarize",
		workflow.Step{
			Key:      "draft",
			ReadOnly: true,
			Handler: func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				return "summary:" + vars["topic"].(string), nil
			},
		},
	)
	eng := &workflow.Engine{Builtins: handlers}
	step, err := workflow.AsStep(eng, doc, nil, workflow.SubWorkflowOptions[subIn, subOut]{
		FromReport: func(rep workflow.RunReport) (subOut, error) {
			return subOut{Summary: rep.Outputs["draft"].(string)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := step.(pattern.Specer).Spec()
	if !ok || !spec.ReadOnly {
		t.Fatalf("Spec = (%+v, %t), want ReadOnly=true", spec, ok)
	}
	res, err := step.Run(t.Context(), pattern.Brief[subIn]{Input: subIn{Topic: "codegraph"}})
	if err != nil || res.Status != status.ResultOK || res.Output.Summary != "summary:codegraph" {
		t.Fatalf("AsStep.Run = (%+v, %v), want summary:codegraph", res, err)
	}
}

func TestFanOutCallsEngineConsolidateOnWritableSlices(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	doc := &skilldoc.Doc{
		Name:  "fan-consolidate",
		Front: skilldoc.Frontmatter{Writes: []string{"a/**", "b/**"}},
		Stages: []skilldoc.Stage{{
			Key:  "work",
			Kind: skilldoc.StageFanOut,
			Over: "inputs.slices",
			Steps: []skilldoc.Stage{{
				Key:      "edit",
				Kind:     skilldoc.StageBuiltin,
				Use:      "noop",
				ReadOnly: false,
			}},
		}},
	}
	var gotSlices int
	eng := &workflow.Engine{
		Base:     subagents.LaunchSpec{Workdir: root},
		Builtins: map[string]workflow.Handler{"noop": func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) { return "ok", nil }},
		Consolidate: func(_ context.Context, _ skilldoc.Stage, slices []workflow.Slice, _ []workflow.StageReport) (*subagents.Consolidation, error) {
			gotSlices = len(slices)
			return &subagents.Consolidation{Status: status.ResultOK}, nil
		},
	}
	rep, err := eng.Run(t.Context(), doc, workflow.Vars{
		"slices": []workflow.Slice{
			{Key: "sa", Dir: "a", Owns: []string{"a/**"}},
			{Key: "sb", Dir: "b", Owns: []string{"b/**"}},
		},
	}, nil)
	if err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("Run = (%+v, %v), want passed", rep, err)
	}
	if gotSlices != 2 || rep.Stages[0].Consolidation == nil || rep.Stages[0].Consolidation.Status != status.ResultOK {
		t.Fatalf("Consolidation = (%d slices, %+v), want 2 slices and ResultOK", gotSlices, rep.Stages[0].Consolidation)
	}
}

type captureTraceExec struct {
	mu     sync.Mutex
	traces []subagents.Trace
}

func (c *captureTraceExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	c.mu.Lock()
	c.traces = append(c.traces, spec.Trace)
	c.mu.Unlock()
	return subagents.Completion{
		Trace:    spec.Trace,
		Status:   status.DispatchOK,
		Answer:   `{"status":"done","summary":"ok"}`,
		Handback: &subagents.Handback{Status: status.HandbackDone, Summary: "ok"},
	}, nil
}

// tracedChildStep wraps a one-stage child workflow as a step that also reports its events to onEvent.
func tracedChildStep(
	t *testing.T, exec *captureTraceExec, onEvent func(workflow.StreamEvent),
) pattern.Step[subIn, subOut] {
	t.Helper()
	childDoc := &skilldoc.Doc{
		Name: "child-wf",
		Stages: []skilldoc.Stage{{
			Key: "inner", Kind: skilldoc.StageAgent, Prose: "do inner work", ReadOnly: true,
		}},
	}
	childEng := &workflow.Engine{
		Base: subagents.LaunchSpec{
			Workdir: t.TempDir(),
			Route: route.Resolved{
				Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
				Login: route.ProviderAnthropic.Login("test"), Model: "sonnet",
				Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
			},
		},
	}
	step, err := workflow.AsStep(childEng, childDoc, exec, workflow.SubWorkflowOptions[subIn, subOut]{
		OnEvent: onEvent,
		FromReport: func(rep workflow.RunReport) (subOut, error) {
			if m, ok := rep.Outputs["inner"].(map[string]any); ok {
				if s, ok := m["summary"].(string); ok {
					return subOut{Summary: s}, nil
				}
			}
			return subOut{Summary: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return step
}

// runParentAround runs step inside a one-stage parent workflow under run-42 and returns the parent's stream events.
func runParentAround(t *testing.T, step pattern.Step[subIn, subOut]) []workflow.StreamEvent {
	t.Helper()
	parentDoc, parentHandlers := workflow.Sequential("parent-wf", workflow.Step{
		Key:      "outer",
		ReadOnly: true,
		Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			res, runErr := step.Run(ctx, pattern.Brief[subIn]{
				Brief: subagents.Brief{ID: ids.DispatchID("d-parent-1")},
				Input: subIn{Topic: "tracing"},
			})
			if runErr != nil || res.Status != status.ResultOK {
				t.Errorf("nested AsStep failed: res=%+v err=%v", res, runErr)
			}
			return res.Output.Summary, runErr
		},
	})
	parentEng := &workflow.Engine{
		Base:     subagents.LaunchSpec{Trace: subagents.Trace{Run: ids.RunID("run-42")}},
		Builtins: parentHandlers,
	}
	stream := parentEng.RunStream(t.Context(), parentDoc, nil, nil)
	var events []workflow.StreamEvent
	for ev := range stream.Chunks() {
		events = append(events, ev)
	}
	rep, err := stream.Wait()
	if err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("parent RunStream = (%+v, %v), want passed", rep, err)
	}
	return events
}

func TestAsStepForwardsStreamEventsPathDepthAndTrace(t *testing.T) {
	exec := &captureTraceExec{}
	var localEvents []workflow.StreamEvent
	var localMu sync.Mutex
	step := tracedChildStep(t, exec, func(ev workflow.StreamEvent) {
		localMu.Lock()
		localEvents = append(localEvents, ev)
		localMu.Unlock()
	})
	parentEvents := runParentAround(t, step)

	wantPath := []string{"outer", "child-wf"}
	foundInParent := false
	for _, ev := range parentEvents {
		if ev.Workflow == "child-wf" && ev.Stage == "inner" && ev.Kind == workflow.EventStageComplete {
			if ev.Depth != 1 || !slices.Equal(ev.Path, wantPath) {
				t.Fatalf("child event path/depth = (%v, %d), want (%v, 1)", ev.Path, ev.Depth, wantPath)
			}
			foundInParent = true
		}
	}
	if !foundInParent {
		t.Fatalf("expected child-wf/inner stage_complete event forwarded to parent RunStream; got %+v", parentEvents)
	}
	if len(localEvents) == 0 {
		t.Fatal("expected opts.OnEvent to also receive child workflow events")
	}
	if len(exec.traces) != 1 {
		t.Fatalf("expected 1 child dispatch trace, got %d", len(exec.traces))
	}
	tr := exec.traces[0]
	if tr.Run != ids.RunID("run-42") || tr.Parent != ids.DispatchID("d-parent-1") || tr.Order == "" {
		t.Fatalf("propagated trace = %+v, want Run=run-42 Parent=d-parent-1 non-empty Order", tr)
	}
}

func TestAsStepEnforcesMaxDepthAndIsConcurrentSafe(t *testing.T) {
	childDoc, childHandlers := workflow.Sequential("deep", workflow.Step{
		Key:      "leaf",
		ReadOnly: true,
		Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			path, depth := workflow.NestingFromContext(ctx)
			return strings.Join(path, "/") + "#" + string(rune('0'+depth)), nil
		},
	})
	step, err := workflow.AsStep(&workflow.Engine{Builtins: childHandlers}, childDoc, nil, workflow.SubWorkflowOptions[subIn, subOut]{
		MaxDepth: 2,
		FromReport: func(rep workflow.RunReport) (subOut, error) {
			return subOut{Summary: rep.Outputs["leaf"].(string)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Depth 2 already in ctx -> nextDepth 3 exceeds MaxDepth 2.
	deepCtx := workflow.WithNesting(t.Context(), []string{"root", "mid"}, 2)
	res, err := step.Run(deepCtx, pattern.Brief[subIn]{Input: subIn{Topic: "x"}})
	if err != nil || res.Status != status.ResultFailed || res.Err == nil || !strings.Contains(res.Err.Message, "max workflow depth 2 exceeded") {
		t.Fatalf("expected max depth failure, got res=%+v err=%v", res, err)
	}

	// Concurrent runs with distinct ctx emitters must not race on shared Engine.
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var count int
			ctx := workflow.WithEventEmitter(t.Context(), func(workflow.StreamEvent) { count++ })
			r, runErr := step.Run(ctx, pattern.Brief[subIn]{Input: subIn{Topic: "ok"}})
			if runErr != nil || r.Status != status.ResultOK || count == 0 {
				t.Errorf("concurrent run %d failed: res=%+v err=%v events=%d", idx, r, runErr, count)
			}
		}(i)
	}
	wg.Wait()
}

type noopSpan struct{ ended *int }

func (n noopSpan) SetAttributes(...telemetry.SpanAttr) {}
func (n noopSpan) SetError(string)                     {}
func (n noopSpan) End()                                { *n.ended++ }

type countingTracer struct {
	mu      sync.Mutex
	started []string
	ended   int
}

func (c *countingTracer) Start(ctx context.Context, name string, _ ...telemetry.SpanAttr) (context.Context, telemetry.Span) {
	c.mu.Lock()
	c.started = append(c.started, name)
	c.mu.Unlock()
	return ctx, noopSpan{ended: &c.ended}
}

func TestBridgeEventsCapturesNestedAsStepSpans(t *testing.T) {
	childDoc, childHandlers := workflow.Sequential("child", workflow.Step{
		Key: "work", ReadOnly: true,
		Handler: func(context.Context, skilldoc.Stage, workflow.Vars) (any, error) { return "done", nil },
	})
	step, err := workflow.AsStep(&workflow.Engine{Builtins: childHandlers}, childDoc, nil, workflow.SubWorkflowOptions[subIn, subOut]{
		FromReport: func(rep workflow.RunReport) (subOut, error) {
			return subOut{Summary: rep.Outputs["work"].(string)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parentDoc, parentHandlers := workflow.Sequential("parent", workflow.Step{
		Key: "call", ReadOnly: true,
		Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			res, runErr := step.Run(ctx, pattern.Brief[subIn]{Input: subIn{Topic: "otel"}})
			return res.Output.Summary, runErr
		},
	})
	tr := &countingTracer{}
	onEvent, closeBridge := workflow.BridgeEvents(t.Context(), tr)
	defer closeBridge()

	eng := &workflow.Engine{Builtins: parentHandlers, OnEvent: onEvent}
	if rep, err := eng.Run(t.Context(), parentDoc, nil, nil); err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("parent Run = (%+v, %v)", rep, err)
	}
	closeBridge()
	if len(tr.started) < 2 || tr.ended != len(tr.started) {
		t.Fatalf("spans started=%v ended=%d, want >=2 and all ended", tr.started, tr.ended)
	}
}
